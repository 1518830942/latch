package todo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/1518830942/mybox/internal/media"
	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/osopen"
	"github.com/1518830942/mybox/internal/store"
)

var samplePNGBytes = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
	0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
	0x42, 0x60, 0x82,
}

type mockClipboard struct {
	mu   sync.Mutex
	data ClipboardData
	err  error
}

func (m *mockClipboard) Set(d ClipboardData, err error) {
	m.mu.Lock()
	m.data = d
	m.err = err
	m.mu.Unlock()
}

func (m *mockClipboard) Read() (ClipboardData, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data, m.err
}

func openTestTodo(t *testing.T) (*Service, *store.Store, *media.Server, *mockClipboard, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "data"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	mediaSrv, err := media.Start()
	if err != nil {
		_ = st.Close()
		t.Fatalf("media.Start failed: %v", err)
	}
	clip := &mockClipboard{}
	svc := New(st, mediaSrv, clip)

	t.Cleanup(func() {
		_ = mediaSrv.Close(context.Background())
		_ = st.Close()
	})
	return svc, st, mediaSrv, clip, root
}

func fetchPreviewBytes(t *testing.T, previewURL string) (int, []byte) {
	t.Helper()
	client := netutil.NewLoopbackTestClient(5 * time.Second)
	resp, err := client.Get(previewURL)
	if err != nil {
		t.Fatalf("GET %s failed: %v", previewURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll %s failed: %v", previewURL, err)
	}
	return resp.StatusCode, body
}

func assertFileIntact(t *testing.T, step, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("[%s] external user file %s was deleted or inaccessible: %v", step, path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("[%s] external user file %s content modified: got %d bytes, want %d bytes", step, path, len(got), len(want))
	}
}

func TestExternalFilesNeverDeletedAcrossDeleteRestoreCycle(t *testing.T) {
	svc, st, _, _, root := openTestTodo(t)

	extDir := filepath.Join(root, "user_desktop")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatalf("mkdir user_desktop: %v", err)
	}

	extImgPath := filepath.Join(extDir, "design_mockup.png")
	extDocPath := filepath.Join(extDir, "contract_final.pdf")
	extExtraImg := filepath.Join(extDir, "architecture.webp")

	imgBytes := append([]byte(nil), samplePNGBytes...)
	docBytes := []byte("%PDF-1.7-important-user-contract-never-delete")
	webpBytes := []byte("RIFF-fake-webp-payload")

	for p, b := range map[string][]byte{
		extImgPath:  imgBytes,
		extDocPath:  docBytes,
		extExtraImg: webpBytes,
	} {
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	// Verify isManagedAttachmentPath rejects external files and ".." traversal escapes.
	if svc.isManagedAttachmentPath(extImgPath) {
		t.Fatal("external image path must not be classified as managed")
	}
	escapePath := filepath.Join(st.AttachmentsDir(), "..", "mybox.db")
	if svc.isManagedAttachmentPath(escapePath) {
		t.Fatal(".. traversal path must not be classified as managed")
	}
	siblingPrefixPath := st.AttachmentsDir() + "-evil/shot.png"
	if svc.isManagedAttachmentPath(siblingPrefixPath) {
		t.Fatal("sibling prefix path must not be classified as managed")
	}

	// 1. AddFiles with external .png and .pdf, plus AttachPath with .webp.
	item, err := svc.AddFiles([]string{extImgPath, extDocPath}, "评审视觉与合同", "周五前确认")
	if err != nil {
		t.Fatalf("AddFiles failed: %v", err)
	}
	extraAtt, err := svc.AttachPath(item.ID, extExtraImg)
	if err != nil {
		t.Fatalf("AttachPath failed: %v", err)
	}
	if extraAtt.Kind != KindImage || extraAtt.Managed || extraAtt.PreviewURL == "" {
		t.Fatalf("expected external .webp to be KindImage, Managed=false, PreviewURL!=empty; got %+v", extraAtt)
	}

	loaded, err := svc.Get(item.ID)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if len(loaded.Attachments) != 3 {
		t.Fatalf("expected 3 attachments, got %d", len(loaded.Attachments))
	}
	for _, att := range loaded.Attachments {
		if att.Managed {
			t.Fatalf("external attachment %s must NEVER have Managed=true", att.Label)
		}
		if att.Label == "design_mockup.png" {
			if att.Kind != KindImage || att.PreviewURL == "" {
				t.Fatalf("external .png expected KindImage + PreviewURL, got %+v", att)
			}
			code, body := fetchPreviewBytes(t, att.PreviewURL)
			if code != http.StatusOK || !bytes.Equal(body, imgBytes) {
				t.Fatalf("external .png preview HTTP=%d len=%d", code, len(body))
			}
		}
		if att.Label == "contract_final.pdf" && att.Kind != KindFile {
			t.Fatalf("external .pdf expected KindFile, got %s", att.Kind)
		}
	}

	// Detach one external attachment individually -> external file must remain intact.
	if err := svc.RemoveAttachment(loaded.ID, extraAtt.ID); err != nil {
		t.Fatalf("RemoveAttachment failed: %v", err)
	}
	assertFileIntact(t, "after RemoveAttachment", extExtraImg, webpBytes)

	// 2. First Delete -> external files must remain 100% intact!
	snap, err := svc.Delete(loaded.ID)
	if err != nil {
		t.Fatalf("first Delete failed: %v", err)
	}
	assertFileIntact(t, "after first Delete", extImgPath, imgBytes)
	assertFileIntact(t, "after first Delete", extDocPath, docBytes)

	// Tamper snapshot in memory to simulate historical bug where Managed was flipped to true on external files.
	for i := range snap.Item.Attachments {
		snap.Item.Attachments[i].Managed = true
	}

	// 3. Restore -> external files must remain intact AND Managed must be strictly forced back to false!
	restored, err := svc.Restore(snap)
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	assertFileIntact(t, "after Restore", extImgPath, imgBytes)
	assertFileIntact(t, "after Restore", extDocPath, docBytes)

	for _, att := range restored.Attachments {
		if att.Managed {
			t.Fatalf("Restore failed to clamp external attachment %s Managed=false!", att.Target)
		}
		if att.Kind == KindImage {
			code, body := fetchPreviewBytes(t, att.PreviewURL)
			if code != http.StatusOK || !bytes.Equal(body, imgBytes) {
				t.Fatalf("PreviewURL after Restore broken: status=%d", code)
			}
		}
	}

	// 4. Second Delete after Restore -> external files must STILL remain 100% intact!
	if _, err := svc.Delete(restored.ID); err != nil {
		t.Fatalf("second Delete failed: %v", err)
	}
	assertFileIntact(t, "after second Delete", extImgPath, imgBytes)
	assertFileIntact(t, "after second Delete", extDocPath, docBytes)
	assertFileIntact(t, "final check", extExtraImg, webpBytes)
}

func TestManagedScreenshotDeleteCleanupAndRestore(t *testing.T) {
	svc, st, _, clip, _ := openTestTodo(t)

	// Paste a pure screenshot via clipboard.
	clip.Set(ClipboardData{
		Text:     "",
		ImagePNG: samplePNGBytes,
	}, nil)

	item, err := svc.AddFromClipboard("登录页样式走查")
	if err != nil {
		t.Fatalf("AddFromClipboard screenshot failed: %v", err)
	}
	if len(item.Attachments) != 1 {
		t.Fatalf("expected 1 managed screenshot attachment, got %d", len(item.Attachments))
	}
	shotAtt := item.Attachments[0]
	if !shotAtt.Managed || shotAtt.Kind != KindImage || shotAtt.PreviewURL == "" {
		t.Fatalf("unexpected screenshot attachment metadata: %+v", shotAtt)
	}
	if !svc.isManagedAttachmentPath(shotAtt.Target) {
		t.Fatalf("managed screenshot path %s should reside inside %s", shotAtt.Target, st.AttachmentsDir())
	}

	code, body := fetchPreviewBytes(t, shotAtt.PreviewURL)
	if code != http.StatusOK || !bytes.Equal(body, samplePNGBytes) {
		t.Fatalf("initial PreviewURL fetch status=%d bytes match=%v", code, bytes.Equal(body, samplePNGBytes))
	}
	oldPreviewURL := shotAtt.PreviewURL
	managedDiskPath := shotAtt.Target

	// Delete todo -> managed screenshot file on disk MUST be cleaned up and media route unregistered.
	snap, err := svc.Delete(item.ID)
	if err != nil {
		t.Fatalf("Delete managed screenshot todo failed: %v", err)
	}
	if _, statErr := os.Stat(managedDiskPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected managed screenshot %s removed from disk after Delete, got statErr=%v", managedDiskPath, statErr)
	}
	codeAfterDel, _ := fetchPreviewBytes(t, oldPreviewURL)
	if codeAfterDel != http.StatusNotFound {
		t.Fatalf("expected unregistered PreviewURL to return 404 after Delete, got %d", codeAfterDel)
	}

	// Restore todo (⌘Z undo) -> managed screenshot bytes AND PreviewURL must 100% recover!
	restored, err := svc.Restore(snap)
	if err != nil {
		t.Fatalf("Restore managed screenshot todo failed: %v", err)
	}
	if len(restored.Attachments) != 1 {
		t.Fatalf("expected 1 restored attachment, got %d", len(restored.Attachments))
	}
	rAtt := restored.Attachments[0]
	if !rAtt.Managed || rAtt.Missing || rAtt.PreviewURL == "" {
		t.Fatalf("unexpected restored attachment state: %+v", rAtt)
	}
	diskBytes, err := os.ReadFile(rAtt.Target)
	if err != nil || !bytes.Equal(diskBytes, samplePNGBytes) {
		t.Fatalf("restored screenshot disk bytes mismatch: err=%v", err)
	}
	codeAfterRestore, restoredHTTPBytes := fetchPreviewBytes(t, rAtt.PreviewURL)
	if codeAfterRestore != http.StatusOK || !bytes.Equal(restoredHTTPBytes, samplePNGBytes) {
		t.Fatalf("restored PreviewURL HTTP=%d match=%v", codeAfterRestore, bytes.Equal(restoredHTTPBytes, samplePNGBytes))
	}

	// Verify cold restart on a brand-new media.Server re-registers PreviewURL with new port/token.
	newMediaSrv, err := media.Start()
	if err != nil {
		t.Fatalf("second media.Start: %v", err)
	}
	defer newMediaSrv.Close(context.Background())

	restartedSvc := New(st, newMediaSrv, clip)
	summary, err := restartedSvc.List("", "")
	if err != nil || len(summary.Items) != 1 {
		t.Fatalf("restarted List failed: len=%d err=%v", len(summary.Items), err)
	}
	coldPreviewURL := summary.Items[0].Attachments[0].PreviewURL
	if coldPreviewURL == "" || coldPreviewURL == rAtt.PreviewURL {
		t.Fatalf("expected fresh PreviewURL bound to new media server, got %q", coldPreviewURL)
	}
	coldCode, coldBody := fetchPreviewBytes(t, coldPreviewURL)
	if coldCode != http.StatusOK || !bytes.Equal(coldBody, samplePNGBytes) {
		t.Fatalf("cold restart PreviewURL HTTP=%d", coldCode)
	}
}

func TestClipboardFormatPriorityAndSensitiveGuard(t *testing.T) {
	// 0. MyGoClipboard cold-start guard before mygo.App.Run(): must safely return empty without panicking.
	coldData, coldErr := (MyGoClipboard{}).Read()
	if coldErr != nil || coldData.Text != "" || len(coldData.Files) != 0 || len(coldData.ImagePNG) != 0 {
		t.Fatalf("expected empty MyGoClipboard read when app not ready, got data=%+v err=%v", coldData, coldErr)
	}

	svc, st, _, clip, root := openTestTodo(t)

	// 1. Word/Excel rich copy: BOTH Text AND ImagePNG present -> Text MUST win, ImagePNG discarded!
	clip.Set(ClipboardData{
		Text:     "季度营收增长 32.5%",
		ImagePNG: samplePNGBytes,
	}, nil)

	peeked, err := svc.PeekClipboard()
	if err != nil {
		t.Fatalf("PeekClipboard: %v", err)
	}
	if peeked.Text != "季度营收增长 32.5%" || len(peeked.ImagePNG) != 0 {
		t.Fatalf("expected Text to win and ImagePNG stripped, got %+v", peeked)
	}

	textItem, err := svc.AddFromClipboard("财务复核")
	if err != nil {
		t.Fatalf("AddFromClipboard rich text: %v", err)
	}
	if textItem.Title != "季度营收增长 32.5%" || textItem.Note != "财务复核" {
		t.Fatalf("unexpected text todo item: %+v", textItem)
	}
	if len(textItem.Attachments) != 0 {
		t.Fatalf("expected 0 image attachments when text was present, got %+v", textItem.Attachments)
	}
	attEntries, _ := os.ReadDir(st.AttachmentsDir())
	if len(attEntries) != 0 {
		t.Fatalf("expected 0 managed PNGs written to AttachmentsDir for rich text copy, got %d", len(attEntries))
	}

	// 2. Files + Text + ImagePNG all present -> Files MUST win (#1 priority)!
	localFile := filepath.Join(root, "report.txt")
	_ = os.WriteFile(localFile, []byte("report"), 0o644)
	clip.Set(ClipboardData{
		Files:    []string{localFile},
		Text:     "report.txt",
		ImagePNG: samplePNGBytes,
	}, nil)
	fileItem, err := svc.AddFromClipboard("")
	if err != nil {
		t.Fatalf("AddFromClipboard files: %v", err)
	}
	if len(fileItem.Attachments) != 1 || fileItem.Attachments[0].Kind != KindFile || fileItem.Attachments[0].Managed {
		t.Fatalf("expected unmanaged KindFile attachment from clipboard files, got %+v", fileItem.Attachments)
	}

	// 3. Whitespace-only Text + ImagePNG -> treated as pure screenshot (#3 priority)!
	clip.Set(ClipboardData{
		Text:     "   \n\t  ",
		ImagePNG: samplePNGBytes,
	}, nil)
	imgItem, err := svc.AddFromClipboard("")
	if err != nil {
		t.Fatalf("AddFromClipboard pure screenshot: %v", err)
	}
	if len(imgItem.Attachments) != 1 || imgItem.Attachments[0].Kind != KindImage || !imgItem.Attachments[0].Managed {
		t.Fatalf("expected managed KindImage screenshot, got %+v", imgItem.Attachments)
	}

	// 4. Sensitive password manager clipboard -> PeekClipboard returns empty & AddFromClipboard rejects!
	clip.Set(ClipboardData{
		Text:      "super-secret-password",
		ImagePNG:  samplePNGBytes,
		Sensitive: true,
	}, nil)
	sensPeek, err := svc.PeekClipboard()
	if err != nil || sensPeek.Text != "" || len(sensPeek.ImagePNG) != 0 {
		t.Fatalf("expected empty peek for sensitive clipboard, got %+v err=%v", sensPeek, err)
	}
	if _, err := svc.AddFromClipboard(""); !errors.Is(err, ErrEmptyClipboard) {
		t.Fatalf("expected ErrEmptyClipboard for sensitive clipboard, got %v", err)
	}
}

func TestSecurityValidationPluginBridgeAndOfflineMissing(t *testing.T) {
	svc, st, _, _, root := openTestTodo(t)

	baseItem, err := svc.Add("整理接口文档", "包含鉴权说明", "manual", "")
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	// Reject dangerous URL schemes across AttachURL, CreateTodoWithURL, and CreateTodoFromPlugin.
	badURLs := []string{
		"javascript:alert(1)",
		"JAVASCRIPT:evil()",
		"data:text/html,<script>alert(1)</script>",
		"file:///etc/passwd",
		"vbscript:msgbox(1)",
		"https://example.com/bad\nheader",
	}
	for _, bad := range badURLs {
		if _, err := svc.AttachURL(baseItem.ID, "bad", bad); err == nil {
			t.Fatalf("AttachURL failed to reject unsafe URL %q", bad)
		}
		if _, err := svc.CreateTodoWithURL("bad", "", "favorites", "", "bad", bad); err == nil {
			t.Fatalf("CreateTodoWithURL failed to reject unsafe URL %q", bad)
		}
		if _, err := svc.CreateTodoFromPlugin("demo-plugin", "bad", "", [][3]string{{KindURL, "bad", bad}}); err == nil {
			t.Fatalf("CreateTodoFromPlugin failed to reject unsafe URL %q", bad)
		}
	}

	// Valid HTTP(S) URL attachment and CreateTodoWithURL bridge.
	urlAtt, err := svc.AttachURL(baseItem.ID, "Go 官方文档", "https://go.dev/doc/")
	if err != nil || urlAtt.Kind != KindURL || urlAtt.Managed {
		t.Fatalf("AttachURL valid failed: att=%+v err=%v", urlAtt, err)
	}
	favTodoID, err := svc.CreateTodoWithURL("阅读知乎专栏", "周末精读", "favorites", "fav_1", "知乎专栏", "https://zhuanlan.zhihu.com/p/123456")
	if err != nil || favTodoID == "" {
		t.Fatalf("CreateTodoWithURL failed: id=%q err=%v", favTodoID, err)
	}

	// CreateTodoFromPlugin: even if plugin passes a path inside AttachmentsDir() or claims a .txt file is KindImage,
	// Managed MUST remain false and non-image extension MUST be downgraded to KindFile!
	plantedInManaged := filepath.Join(st.AttachmentsDir(), "plugin_planted.png")
	_ = os.WriteFile(plantedInManaged, samplePNGBytes, 0o644)
	secretTxt := filepath.Join(root, "secret.txt")
	_ = os.WriteFile(secretTxt, []byte("not-an-image"), 0o644)

	plugTodoID, err := svc.CreateTodoFromPlugin("quick-notes", "插件同步待办", "来自速记便签", [][3]string{
		{KindImage, "planted", plantedInManaged},
		{KindImage, "secret", secretTxt},
		{KindURL, "官网", "https://example.com/docs"},
	})
	if err != nil {
		t.Fatalf("CreateTodoFromPlugin failed: %v", err)
	}
	plugItem, err := svc.Get(plugTodoID)
	if err != nil {
		t.Fatalf("Get plugTodoID: %v", err)
	}
	for _, att := range plugItem.Attachments {
		if att.Managed {
			t.Fatalf("plugin attachment %s must NEVER be marked Managed=true!", att.Label)
		}
		if att.Label == "secret" && (att.Kind != KindFile || att.PreviewURL != "") {
			t.Fatalf("non-image plugin file must be downgraded to KindFile without PreviewURL, got %+v", att)
		}
	}
	// Deleting plugin todo must NOT delete plantedInManaged because Managed was strictly false!
	if _, err := svc.Delete(plugTodoID); err != nil {
		t.Fatalf("Delete plugTodoID: %v", err)
	}
	assertFileIntact(t, "after deleting plugin todo", plantedInManaged, samplePNGBytes)

	// Offline attachment detection (Missing: true).
	offlineFile := filepath.Join(root, "ephemeral_draft.docx")
	_ = os.WriteFile(offlineFile, []byte("draft"), 0o644)
	offAtt, err := svc.AttachPath(baseItem.ID, offlineFile)
	if err != nil {
		t.Fatalf("AttachPath offlineFile: %v", err)
	}
	if err := os.Remove(offlineFile); err != nil {
		t.Fatalf("remove offlineFile: %v", err)
	}

	// Search via pinyin initials ("zljk" -> "整理接口文档"), verify Missing: true on deleted attachment.
	sum, err := svc.List(StatusTodo, "zljk")
	if err != nil {
		t.Fatalf("List pinyin search: %v", err)
	}
	if len(sum.Items) != 1 || sum.Items[0].ID != baseItem.ID {
		t.Fatalf("expected pinyin query 'zljk' to match baseItem, got %+v", sum.Items)
	}
	foundOffline := false
	for _, a := range sum.Items[0].Attachments {
		if a.ID == offAtt.ID && a.Missing {
			foundOffline = true
		}
	}
	if !foundOffline {
		t.Fatal("expected externally removed attachment to report Missing=true")
	}

	// UpdateText, Toggle, and headless OpenAttachment / RevealAttachment.
	updated, err := svc.UpdateText(baseItem.ID, "整理网关接口文档", "已补充错误码")
	if err != nil || updated.Title != "整理网关接口文档" {
		t.Fatalf("UpdateText: %+v err=%v", updated, err)
	}
	toggledDone, err := svc.Toggle(baseItem.ID)
	if err != nil || toggledDone.Status != StatusDone || toggledDone.CompletedAt == 0 {
		t.Fatalf("Toggle to done: %+v err=%v", toggledDone, err)
	}
	toggledBack, err := svc.Toggle(baseItem.ID)
	if err != nil || toggledBack.Status != StatusTodo || toggledBack.CompletedAt != 0 {
		t.Fatalf("Toggle back to todo: %+v err=%v", toggledBack, err)
	}

	var openCount atomic.Int32
	svc.SetOnOpenAction(func() { openCount.Add(1) })
	restoreRunner := osopen.SetRunner(func(spec osopen.CommandSpec) error {
		return nil
	})
	defer restoreRunner()

	if err := svc.OpenAttachment(urlAtt); err != nil {
		t.Fatalf("OpenAttachment URL: %v", err)
	}
	if err := svc.RevealAttachment(urlAtt); err == nil {
		t.Fatal("expected RevealAttachment on KindURL to return error")
	}
	if openCount.Load() != 1 {
		t.Fatalf("expected onOpen callback count=1, got %d", openCount.Load())
	}
}
