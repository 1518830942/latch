package vault

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/1518830942/latch/internal/osopen"
	"github.com/1518830942/latch/internal/store"
)

func openTestVault(t *testing.T) (*Service, *store.Store, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "data"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return New(st), st, root
}

func TestFileInConcurrentMoveZeroOverwriteAndLoss(t *testing.T) {
	t.Run("auto_suggest_16_goroutines_move", func(t *testing.T) {
		svc, _, root := openTestVault(t)
		projDir := filepath.Join(root, "vault", "技术部", "核心引擎")
		proj, err := svc.AddProject("技术部", "核心引擎", projDir)
		if err != nil {
			t.Fatalf("AddProject failed: %v", err)
		}

		const workers = 16
		srcPaths := make([]string, workers)
		wantPayloads := make(map[string]bool, workers)
		for i := 0; i < workers; i++ {
			dir := filepath.Join(root, "incoming_auto", fmt.Sprintf("w_%02d", i))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("mkdir incoming: %v", err)
			}
			p := filepath.Join(dir, "总体方案.docx")
			payload := fmt.Sprintf("unique-auto-payload-%02d-%s", i, strings.Repeat("X", 64))
			if err := os.WriteFile(p, []byte(payload), 0o644); err != nil {
				t.Fatalf("write incoming: %v", err)
			}
			srcPaths[i] = p
			wantPayloads[payload] = true
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, errs[idx] = svc.FileIn(FileInRequest{
					ProjectID:  proj.ID,
					SourcePath: srcPaths[idx],
					Note:       fmt.Sprintf("worker-%d", idx),
					Move:       true,
				})
			}(i)
		}
		close(start)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d unexpected error: %v", i, err)
			}
			if _, statErr := os.Stat(srcPaths[i]); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("worker %d source file should have been moved, got statErr=%v", i, statErr)
			}
		}

		entries, err := os.ReadDir(projDir)
		if err != nil {
			t.Fatalf("ReadDir projDir: %v", err)
		}
		if len(entries) != workers {
			t.Fatalf("expected %d distinct archived version files on disk, got %d", workers, len(entries))
		}

		gotPayloads := make(map[string]bool, workers)
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(projDir, entry.Name()))
			if err != nil {
				t.Fatalf("read archived file %s: %v", entry.Name(), err)
			}
			gotPayloads[string(data)] = true
		}
		if len(gotPayloads) != workers {
			t.Fatalf("expected %d unique payloads (0 overwrites), got %d", workers, len(gotPayloads))
		}
		for want := range wantPayloads {
			if !gotPayloads[want] {
				t.Fatalf("lost payload: %q", want)
			}
		}

		docs, err := svc.ListDocs(proj.ID, "")
		if err != nil {
			t.Fatalf("ListDocs failed: %v", err)
		}
		if len(docs) != 1 || len(docs[0].Versions) != workers {
			t.Fatalf("expected 1 doc with %d versions, got docs=%d", workers, len(docs))
		}
	})

	t.Run("same_explicit_version_16_goroutines_move_zero_overwrite", func(t *testing.T) {
		svc, _, root := openTestVault(t)
		projDir := filepath.Join(root, "vault", "财务部", "年度预算")
		proj, err := svc.AddProject("财务部", "年度预算", projDir)
		if err != nil {
			t.Fatalf("AddProject failed: %v", err)
		}

		const workers = 16
		srcPaths := make([]string, workers)
		payloadByIdx := make([]string, workers)
		for i := 0; i < workers; i++ {
			dir := filepath.Join(root, "incoming_conflict", fmt.Sprintf("w_%02d", i))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			p := filepath.Join(dir, "预算总表.xlsx")
			payload := fmt.Sprintf("conflict-payload-worker-%02d", i)
			if err := os.WriteFile(p, []byte(payload), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
			srcPaths[i] = p
			payloadByIdx[i] = payload
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, errs[idx] = svc.FileIn(FileInRequest{
					ProjectID:    proj.ID,
					SourcePath:   srcPaths[idx],
					VersionLabel: "1.0",
					Move:         true,
				})
			}(i)
		}
		close(start)
		wg.Wait()

		winnerIdx := -1
		errCount := 0
		for i, err := range errs {
			if err == nil {
				if winnerIdx != -1 {
					t.Fatalf("multiple workers succeeded for explicit same version: %d and %d", winnerIdx, i)
				}
				winnerIdx = i
			} else {
				if !errors.Is(err, ErrTargetExists) {
					t.Fatalf("worker %d expected ErrTargetExists, got %v", i, err)
				}
				errCount++
			}
		}
		if winnerIdx < 0 || errCount != workers-1 {
			t.Fatalf("expected 1 winner and %d conflicts, got winner=%d conflicts=%d", workers-1, winnerIdx, errCount)
		}

		// Verify destination file matches the sole winner's intact payload.
		dstPath := filepath.Join(projDir, "预算总表_v1.0.xlsx")
		dstBytes, err := os.ReadFile(dstPath)
		if err != nil {
			t.Fatalf("read winner destination: %v", err)
		}
		if string(dstBytes) != payloadByIdx[winnerIdx] {
			t.Fatalf("destination payload corrupted or overwritten: got %q, want %q", string(dstBytes), payloadByIdx[winnerIdx])
		}

		// Verify all 15 rejected workers' source files remain 100% untouched on disk!
		for i := 0; i < workers; i++ {
			if i == winnerIdx {
				continue
			}
			srcBytes, err := os.ReadFile(srcPaths[i])
			if err != nil {
				t.Fatalf("rejected worker %d source file was lost! err=%v", i, err)
			}
			if string(srcBytes) != payloadByIdx[i] {
				t.Fatalf("rejected worker %d source file payload altered: got %q, want %q", i, string(srcBytes), payloadByIdx[i])
			}
		}
	})

	t.Run("same_physical_file_in_place_move_never_deletes_self", func(t *testing.T) {
		svc, _, root := openTestVault(t)
		projDir := filepath.Join(root, "vault", "设计部", "品牌视觉")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		proj, err := svc.AddProject("设计部", "品牌视觉", projDir)
		if err != nil {
			t.Fatalf("AddProject: %v", err)
		}

		inPlacePath := filepath.Join(projDir, "规范手册_v1.0.pdf")
		orig := []byte("in-place-physical-file-bytes")
		if err := os.WriteFile(inPlacePath, orig, 0o644); err != nil {
			t.Fatalf("write in-place: %v", err)
		}

		doc, err := svc.FileIn(FileInRequest{
			ProjectID:    proj.ID,
			SourcePath:   inPlacePath,
			VersionLabel: "1.0",
			Note:         "原地登记",
			Move:         true,
		})
		if err != nil {
			t.Fatalf("in-place FileIn failed: %v", err)
		}
		if doc.ActiveFilePath != filepath.Clean(inPlacePath) {
			t.Fatalf("unexpected ActiveFilePath: %s", doc.ActiveFilePath)
		}
		got, err := os.ReadFile(inPlacePath)
		if err != nil || !bytes.Equal(got, orig) {
			t.Fatalf("in-place file deleted or corrupted: err=%v got=%q", err, string(got))
		}
	})
}

func TestFileInDBWriteFailureRollback(t *testing.T) {
	svc, st, root := openTestVault(t)
	projDir := filepath.Join(root, "vault", "研发部", "存储层")
	proj, err := svc.AddProject("研发部", "存储层", projDir)
	if err != nil {
		t.Fatalf("AddProject failed: %v", err)
	}

	srcPath := filepath.Join(root, "架构评审稿.docx")
	origBytes := []byte("critical-original-document-never-lose-me")
	if err := os.WriteFile(srcPath, origBytes, 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}

	// Inject a real SQLite transaction failure right when vault_versions is inserted
	// (after the exclusive file copy to dstPath has already completed on disk).
	_, err = st.ExecWrite(`
		CREATE TRIGGER inject_vault_versions_fail
		BEFORE INSERT ON vault_versions
		BEGIN
			SELECT RAISE(ABORT, 'simulated sqlite write failure');
		END;
	`)
	if err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}

	_, err = svc.FileIn(FileInRequest{
		ProjectID:  proj.ID,
		SourcePath: srcPath,
		Move:       true,
	})
	if err == nil {
		t.Fatal("expected FileIn to fail when SQLite write fails")
	}

	// Target copy must have been automatically rolled back from disk.
	expectedDst := filepath.Join(projDir, "架构评审稿_v1.0.docx")
	if _, statErr := os.Stat(expectedDst); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected rolled-back destination %s to not exist, got statErr=%v", expectedDst, statErr)
	}

	// Original source file must remain 100% intact despite Move: true.
	survivingBytes, readErr := os.ReadFile(srcPath)
	if readErr != nil {
		t.Fatalf("source file was lost after DB failure! err=%v", readErr)
	}
	if !bytes.Equal(survivingBytes, origBytes) {
		t.Fatalf("source file bytes mismatch after rollback")
	}

	// Drop trigger and confirm subsequent archive succeeds cleanly.
	if _, err := st.ExecWrite(`DROP TRIGGER inject_vault_versions_fail;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	doc, err := svc.FileIn(FileInRequest{
		ProjectID:  proj.ID,
		SourcePath: srcPath,
		Move:       true,
	})
	if err != nil {
		t.Fatalf("FileIn after recovery failed: %v", err)
	}
	if doc.ActiveVersionLabel != "1.0" {
		t.Fatalf("expected ActiveVersionLabel=1.0, got %s", doc.ActiveVersionLabel)
	}
	gotDst, err := os.ReadFile(expectedDst)
	if err != nil || !bytes.Equal(gotDst, origBytes) {
		t.Fatalf("archived destination missing or altered after recovery: err=%v", err)
	}
}

func TestParseAndFormatVersionedFilename(t *testing.T) {
	cases := []struct {
		name       string
		input      string
		wantDoc    string
		wantVer    string
		wantExt    string
		formatVer  string
		wantFormat string
		reparseVer string
	}{
		{
			name:       "dotfile_env",
			input:      ".env",
			wantDoc:    ".env",
			wantVer:    "",
			wantExt:    "",
			formatVer:  "1.0",
			wantFormat: ".env_v1.0",
			reparseVer: "1.0",
		},
		{
			name:       "dotfile_env_versioned",
			input:      ".env_v1.0",
			wantDoc:    ".env",
			wantVer:    "1.0",
			wantExt:    "",
			formatVer:  "1.0",
			wantFormat: ".env_v1.0",
			reparseVer: "1.0",
		},
		{
			name:       "dotfile_gitignore",
			input:      ".gitignore",
			wantDoc:    ".gitignore",
			wantVer:    "",
			wantExt:    "",
			formatVer:  "1.0",
			wantFormat: ".gitignore_v1.0",
			reparseVer: "1.0",
		},
		{
			name:       "extensionless_makefile",
			input:      "Makefile",
			wantDoc:    "Makefile",
			wantVer:    "",
			wantExt:    "",
			formatVer:  "1.0",
			wantFormat: "Makefile_v1.0",
			reparseVer: "1.0",
		},
		{
			name:       "extensionless_makefile_versioned",
			input:      "Makefile_v1.0",
			wantDoc:    "Makefile",
			wantVer:    "1.0",
			wantExt:    "",
			formatVer:  "1.1",
			wantFormat: "Makefile_v1.1",
			reparseVer: "1.1",
		},
		{
			name:       "double_vV_prefix",
			input:      "首页方案_vV2.0.docx",
			wantDoc:    "首页方案",
			wantVer:    "2.0",
			wantExt:    ".docx",
			formatVer:  "vV2.0",
			wantFormat: "首页方案_v2.0.docx",
			reparseVer: "2.0",
		},
		{
			name:       "standard_docx",
			input:      "首页方案.docx",
			wantDoc:    "首页方案",
			wantVer:    "",
			wantExt:    ".docx",
			formatVer:  "1.0",
			wantFormat: "首页方案_v1.0.docx",
			reparseVer: "1.0",
		},
		{
			name:       "english_underscore_v_not_version",
			input:      "user_view.docx",
			wantDoc:    "user_view",
			wantVer:    "",
			wantExt:    ".docx",
			formatVer:  "1.0",
			wantFormat: "user_view_v1.0.docx",
			reparseVer: "1.0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, ver, ext := ParseVersionedFilename(tc.input)
			if doc != tc.wantDoc || ver != tc.wantVer || ext != tc.wantExt {
				t.Fatalf("ParseVersionedFilename(%q) = (%q, %q, %q), want (%q, %q, %q)",
					tc.input, doc, ver, ext, tc.wantDoc, tc.wantVer, tc.wantExt)
			}

			formatted := FormatVersionedFilename(doc, tc.formatVer, ext)
			if formatted != tc.wantFormat {
				t.Fatalf("FormatVersionedFilename(%q, %q, %q) = %q, want %q",
					doc, tc.formatVer, ext, formatted, tc.wantFormat)
			}

			doc2, ver2, ext2 := ParseVersionedFilename(formatted)
			if doc2 != tc.wantDoc || ver2 != tc.reparseVer || ext2 != tc.wantExt {
				t.Fatalf("re-parse(%q) = (%q, %q, %q), want (%q, %q, %q)",
					formatted, doc2, ver2, ext2, tc.wantDoc, tc.reparseVer, tc.wantExt)
			}

			// Verify strict second-format idempotency.
			formatted2 := FormatVersionedFilename(doc2, ver2, ext2)
			if formatted2 != formatted {
				t.Fatalf("second FormatVersionedFilename not idempotent: %q != %q", formatted2, formatted)
			}
		})
	}

	// Verify re-archiving an already versioned file ("首页方案_v1.0.docx"), ".env", "Makefile", and "vV2.0" via FileIn.
	svc, _, root := openTestVault(t)
	proj, err := svc.AddProject("产品部", "官网改版", filepath.Join(root, "vault", "产品部", "官网改版"))
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	envSrc := filepath.Join(root, ".env")
	_ = os.WriteFile(envSrc, []byte("PORT=8080"), 0o644)
	envDoc, err := svc.FileIn(FileInRequest{ProjectID: proj.ID, SourcePath: envSrc})
	if err != nil {
		t.Fatalf("FileIn .env: %v", err)
	}
	if filepath.Base(envDoc.ActiveFilePath) != ".env_v1.0" || envDoc.DocName != ".env" || envDoc.Ext != "" {
		t.Fatalf("unexpected .env archive result: %+v", envDoc)
	}

	mkSrc := filepath.Join(root, "Makefile")
	_ = os.WriteFile(mkSrc, []byte("all:\n\tgo build"), 0o644)
	mkDoc, err := svc.FileIn(FileInRequest{ProjectID: proj.ID, SourcePath: mkSrc})
	if err != nil {
		t.Fatalf("FileIn Makefile: %v", err)
	}
	if filepath.Base(mkDoc.ActiveFilePath) != "Makefile_v1.0" || mkDoc.DocName != "Makefile" || mkDoc.Ext != "" {
		t.Fatalf("unexpected Makefile archive result: %+v", mkDoc)
	}

	planSrc := filepath.Join(root, "首页方案.docx")
	_ = os.WriteFile(planSrc, []byte("v1"), 0o644)
	planDoc1, err := svc.FileIn(FileInRequest{ProjectID: proj.ID, SourcePath: planSrc})
	if err != nil {
		t.Fatalf("FileIn 首页方案.docx: %v", err)
	}
	if filepath.Base(planDoc1.ActiveFilePath) != "首页方案_v1.0.docx" {
		t.Fatalf("unexpected first archive filename: %s", planDoc1.ActiveFilePath)
	}

	// Copy archived 首页方案_v1.0.docx outside and archive it again: must become 首页方案_v1.1.docx, NOT 首页方案_v1.0_v1.1.docx!
	editedCopy := filepath.Join(root, "首页方案_v1.0.docx")
	_ = os.WriteFile(editedCopy, []byte("v1.1-edited"), 0o644)
	planDoc2, err := svc.FileIn(FileInRequest{ProjectID: proj.ID, SourcePath: editedCopy})
	if err != nil {
		t.Fatalf("re-archive 首页方案_v1.0.docx: %v", err)
	}
	if filepath.Base(planDoc2.ActiveFilePath) != "首页方案_v1.1.docx" {
		t.Fatalf("expected 首页方案_v1.1.docx, got %s", filepath.Base(planDoc2.ActiveFilePath))
	}

	// Double-prefix "vV2.0" via FileIn must normalize to "2.0".
	planDoc3, err := svc.FileIn(FileInRequest{
		ProjectID:    proj.ID,
		SourcePath:   editedCopy,
		VersionLabel: "vV2.0",
	})
	if err != nil {
		t.Fatalf("FileIn vV2.0: %v", err)
	}
	if planDoc3.ActiveVersionLabel != "2.0" || filepath.Base(planDoc3.ActiveFilePath) != "首页方案_v2.0.docx" {
		t.Fatalf("expected normalized 2.0 / 首页方案_v2.0.docx, got label=%q file=%q",
			planDoc3.ActiveVersionLabel, filepath.Base(planDoc3.ActiveFilePath))
	}

	// SuggestVersion after 2.0 -> 2.1; if 2.1 already exists on disk externally, skips to 2.2.
	if got := svc.SuggestVersion(proj.ID, "首页方案.docx"); got != "2.1" {
		t.Fatalf("SuggestVersion expected 2.1, got %q", got)
	}
	_ = os.WriteFile(filepath.Join(proj.DirPath, "首页方案_v2.1.docx"), []byte("external"), 0o644)
	if got := svc.SuggestVersion(proj.ID, "首页方案.docx"); got != "2.2" {
		t.Fatalf("SuggestVersion with disk collision expected 2.2, got %q", got)
	}

	// Reject traversal / separator / control characters in VersionLabel and DocName.
	for _, badVer := range []string{"../1.0", "1.0/2.0", `1.0\2.0`, "1.0\x00", "vV"} {
		if _, err := svc.FileIn(FileInRequest{
			ProjectID:    proj.ID,
			SourcePath:   editedCopy,
			VersionLabel: badVer,
		}); err == nil {
			t.Fatalf("expected FileIn to reject unsafe VersionLabel %q", badVer)
		}
	}
}

func TestScanBaseDirSelectsHighestSemanticVersion(t *testing.T) {
	svc, _, root := openTestVault(t)
	baseDir := filepath.Join(root, "company_vault")

	gwDir := filepath.Join(baseDir, "技术部", "核心网关")
	webDir := filepath.Join(baseDir, "产品部", "官网改版")
	if err := os.MkdirAll(gwDir, 0o755); err != nil {
		t.Fatalf("mkdir gwDir: %v", err)
	}
	if err := os.MkdirAll(webDir, 0o755); err != nil {
		t.Fatalf("mkdir webDir: %v", err)
	}

	// Lexicographically "1.10" < "1.2", but semantically v1.10 > v1.2 > v1.0!
	for _, name := range []string{
		"总体架构_v1.0.docx",
		"总体架构_v1.10.docx",
		"总体架构_v1.2.docx",
		".env_v1.0",
		"Makefile_v1.3",
	} {
		if err := os.WriteFile(filepath.Join(gwDir, name), []byte(name), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(webDir, "改版排期_v2.0.xlsx"), []byte("schedule"), 0o644); err != nil {
		t.Fatalf("write schedule: %v", err)
	}

	addedProjs, syncedVers, err := svc.ScanBaseDir(baseDir)
	if err != nil {
		t.Fatalf("ScanBaseDir failed: %v", err)
	}
	if addedProjs != 2 || syncedVers != 6 {
		t.Fatalf("ScanBaseDir = (projects=%d, versions=%d), want (2, 6)", addedProjs, syncedVers)
	}

	docs, err := svc.ListDocs("", "ztjg") // pinyin initials for "总体架构"
	if err != nil {
		t.Fatalf("ListDocs pinyin failed: %v", err)
	}
	if len(docs) != 1 {
		t.Fatalf("expected 1 matched doc for ztjg, got %d", len(docs))
	}
	if docs[0].ActiveVersionLabel != "1.10" {
		t.Fatalf("expected highest semantic version 1.10 selected as active, got %q", docs[0].ActiveVersionLabel)
	}
	if len(docs[0].Versions) != 3 || docs[0].Versions[0].VersionLabel != "1.10" || docs[0].Versions[1].VersionLabel != "1.2" || docs[0].Versions[2].VersionLabel != "1.0" {
		t.Fatalf("expected descending semantic order [1.10, 1.2, 1.0], got %+v", docs[0].Versions)
	}
}

func TestMissingFlagSyncAndRemoveProjectSafety(t *testing.T) {
	svc, _, root := openTestVault(t)
	projDir := filepath.Join(root, "vault", "运营部", "双十一活动")
	proj, err := svc.AddProject("运营部", "双十一活动", projDir)
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}

	src1 := filepath.Join(root, "活动方案.docx")
	_ = os.WriteFile(src1, []byte("v1.0-content"), 0o644)
	doc1, err := svc.FileIn(FileInRequest{ProjectID: proj.ID, SourcePath: src1, VersionLabel: "1.0"})
	if err != nil {
		t.Fatalf("FileIn v1.0: %v", err)
	}
	v1ID := doc1.ActiveVersionID
	v1Path := doc1.ActiveFilePath

	_ = os.WriteFile(src1, []byte("v2.0-content"), 0o644)
	doc2, err := svc.FileIn(FileInRequest{ProjectID: proj.ID, SourcePath: src1, VersionLabel: "2.0"})
	if err != nil {
		t.Fatalf("FileIn v2.0: %v", err)
	}
	v2Path := doc2.ActiveFilePath

	// Test SwitchActiveVersion + headless OpenVersion / RevealVersion / SetOnOpenAction.
	if err := svc.SwitchActiveVersion(doc2.ID, v1ID); err != nil {
		t.Fatalf("SwitchActiveVersion: %v", err)
	}

	var openCalls atomic.Int32
	svc.SetOnOpenAction(func() { openCalls.Add(1) })
	restoreRunner := osopen.SetRunner(func(spec osopen.CommandSpec) error {
		return nil
	})
	defer restoreRunner()

	if err := svc.OpenVersion(v1ID); err != nil {
		t.Fatalf("OpenVersion: %v", err)
	}
	if err := svc.RevealVersion(v1ID); err != nil {
		t.Fatalf("RevealVersion: %v", err)
	}
	if openCalls.Load() != 2 {
		t.Fatalf("expected onOpen callback invoked twice, got %d", openCalls.Load())
	}

	// Externally delete active v1.0 file -> ListDocs must mark Missing: true and ActiveMissing: true.
	if err := os.Remove(v1Path); err != nil {
		t.Fatalf("remove v1Path: %v", err)
	}
	docs, err := svc.ListDocs(proj.ID, "")
	if err != nil || len(docs) != 1 {
		t.Fatalf("ListDocs: len=%d err=%v", len(docs), err)
	}
	if !docs[0].ActiveMissing {
		t.Fatal("expected ActiveMissing=true after active file was deleted on disk")
	}
	foundMissingVer := false
	for _, v := range docs[0].Versions {
		if v.ID == v1ID && v.Missing {
			foundMissingVer = true
		}
	}
	if !foundMissingVer {
		t.Fatal("expected deleted version to be marked Missing=true")
	}

	// Externally rename v2.0 to a brand-new document name and call SyncProject:
	// old ghost doc "活动方案" (0 remaining versions) must be cleaned up, and "复盘报告" indexed!
	renamedPath := filepath.Join(projDir, "复盘报告_v1.0.docx")
	if err := os.Rename(v2Path, renamedPath); err != nil {
		t.Fatalf("rename v2Path: %v", err)
	}
	synced, err := svc.SyncProject(proj.ID)
	if err != nil {
		t.Fatalf("SyncProject: %v", err)
	}
	if synced != 1 {
		t.Fatalf("expected 1 newly synced version, got %d", synced)
	}
	docsAfterSync, err := svc.ListDocs(proj.ID, "")
	if err != nil {
		t.Fatalf("ListDocs after sync: %v", err)
	}
	if len(docsAfterSync) != 1 || docsAfterSync[0].DocName != "复盘报告" {
		t.Fatalf("expected ghost doc pruned and only '复盘报告' remaining, got %+v", docsAfterSync)
	}

	// RemoveProject must ONLY unbind SQLite records and NEVER delete projDir or renamedPath on disk!
	if err := svc.RemoveProject(proj.ID); err != nil {
		t.Fatalf("RemoveProject: %v", err)
	}
	projs, err := svc.ListProjects("")
	if err != nil || len(projs) != 0 {
		t.Fatalf("expected 0 projects in DB after RemoveProject, got %d (err=%v)", len(projs), err)
	}
	if fi, err := os.Stat(projDir); err != nil || !fi.IsDir() {
		t.Fatalf("RemoveProject deleted or damaged user directory %s! err=%v", projDir, err)
	}
	if data, err := os.ReadFile(renamedPath); err != nil || string(data) != "v2.0-content" {
		t.Fatalf("RemoveProject deleted or damaged user file %s! err=%v", renamedPath, err)
	}
}

func FuzzParseVersionedFilename(f *testing.F) {
	seeds := []string{
		"",
		".",
		"..",
		"...",
		".env",
		".env_v1.0",
		".gitignore",
		".eslintrc.json",
		"Makefile",
		"Makefile_v1.0",
		"Makefile_v1.0.2",
		"总体方案.docx",
		"总体方案_v1.0.docx",
		"总体方案_vV2.0.docx",
		"user_view.docx",
		"预算_2026.03",
		"node.js_v1",
		"_v1.0.docx",
		"._v1.0",
		"a__v1.0",
		"foo .txt",
		" .txt",
		"../evil/path\x00name_v1.0.pdf",
		`C:\dept\proj\报告_v1.10-rc.1.pdf`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, input string) {
		doc1, ver1, ext1 := ParseVersionedFilename(input)
		if doc1 == "" {
			t.Fatalf("ParseVersionedFilename(%q) returned empty docName", input)
		}
		if hasControlOrSep(doc1) || hasControlOrSep(ver1) || hasControlOrSep(ext1) {
			t.Fatalf("ParseVersionedFilename(%q) leaked control or path separator: (%q, %q, %q)",
				input, doc1, ver1, ext1)
		}
		if doc1 == "." || doc1 == ".." {
			t.Fatalf("ParseVersionedFilename(%q) returned unsafe dot segment %q", input, doc1)
		}

		useVer := ver1
		if useVer == "" {
			useVer = "1.0"
		}

		formatted := FormatVersionedFilename(doc1, useVer, ext1)
		if formatted == "" || formatted == "." || formatted == ".." || hasControlOrSep(formatted) {
			t.Fatalf("FormatVersionedFilename(%q, %q, %q) produced unsafe filename %q",
				doc1, useVer, ext1, formatted)
		}

		doc2, ver2, ext2 := ParseVersionedFilename(formatted)
		if doc2 != doc1 || ver2 != useVer || ext2 != ext1 {
			t.Fatalf("round-trip mismatch for input=%q -> formatted=%q: got (%q, %q, %q), want (%q, %q, %q)",
				input, formatted, doc2, ver2, ext2, doc1, useVer, ext1)
		}

		formatted2 := FormatVersionedFilename(doc2, ver2, ext2)
		if formatted2 != formatted {
			t.Fatalf("idempotency failed: %q != %q", formatted2, formatted)
		}
	})
}
