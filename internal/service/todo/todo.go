package todo

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/1518830942/latch/internal/media"
	"github.com/1518830942/latch/internal/netutil"
	"github.com/1518830942/latch/internal/osopen"
	"github.com/1518830942/latch/internal/pinyin"
	"github.com/1518830942/latch/internal/snapcache"
	"github.com/1518830942/latch/internal/store"
	"github.com/egoist/mygo"
)

// Todo item status constants.
const (
	StatusTodo = "todo"
	StatusDone = "done"
)

// Attachment kind constants.
const (
	KindImage = "image"
	KindFile  = "file"
	KindURL   = "url"
)

var (
	// ErrTodoNotFound indicates the target todo item ID does not exist.
	ErrTodoNotFound = errors.New("未找到对应的待办事项")
	// ErrAttachmentNotFound indicates the target attachment ID does not exist.
	ErrAttachmentNotFound = errors.New("未找到对应的待办附件")
	// ErrEmptyClipboard indicates the clipboard has no usable files, text, or image (or is marked sensitive).
	ErrEmptyClipboard = errors.New("剪贴板中没有可用的文本、文件或截图")
	// ErrInvalidInput indicates invalid or unsafe todo input parameters.
	ErrInvalidInput = errors.New("待办参数无效")
)

// ClipboardData represents a normalized snapshot of system clipboard contents.
type ClipboardData struct {
	Text      string   `json:"text"`
	Files     []string `json:"files"`
	ImagePNG  []byte   `json:"imagePng,omitempty"`
	Sensitive bool     `json:"sensitive"`
}

// ClipboardReader abstracts system clipboard reading so unit tests can inject deterministic payloads.
type ClipboardReader interface {
	Read() (ClipboardData, error)
}

// MyGoClipboard reads from the native MyGo system clipboard safely after the app event loop is ready.
type MyGoClipboard struct{}

// Read inspects native clipboard formats and reads files, text, or screenshot PNG bytes.
func (MyGoClipboard) Read() (ClipboardData, error) {
	if !mygo.App.IsReady() {
		return ClipboardData{}, nil
	}

	formats := mygo.Clipboard.AvailableFormats()
	if hasSensitiveClipboardFormat(formats) {
		return ClipboardData{Sensitive: true}, nil
	}

	files, _ := mygo.Clipboard.ReadFiles()
	cleanFiles := sanitizeClipboardFiles(files)
	text := mygo.Clipboard.ReadText()

	var img []byte
	if len(cleanFiles) == 0 && strings.TrimSpace(text) == "" {
		img = mygo.Clipboard.ReadImage()
	}

	return ClipboardData{
		Text:     text,
		Files:    cleanFiles,
		ImagePNG: img,
	}, nil
}

func hasSensitiveClipboardFormat(formats []string) bool {
	for _, f := range formats {
		lower := strings.ToLower(strings.TrimSpace(f))
		switch lower {
		case "org.nspasteboard.concealedtype",
			"excludeclipboardcontentfrommonitorprocessing",
			"clipboardviewerignore",
			"x-kde-passwordmanagerhint":
			return true
		}
	}
	return false
}

func sanitizeClipboardFiles(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" || hasControlChar(trimmed) {
			continue
		}
		out = append(out, filepath.Clean(trimmed))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Attachment represents a file, image, or URL mounted onto a todo item.
type Attachment struct {
	ID         string `json:"id"`
	TodoID     string `json:"todoId"`
	Kind       string `json:"kind"`
	Label      string `json:"label"`
	Target     string `json:"target"`
	PreviewURL string `json:"previewUrl"`
	Managed    bool   `json:"managed"`
	Missing    bool   `json:"missing"`
	CreatedAt  int64  `json:"createdAt"`
}

// Item represents a todo entry with zero or more attachments.
type Item struct {
	ID          string       `json:"id"`
	Title       string       `json:"title"`
	Note        string       `json:"note"`
	Status      string       `json:"status"`
	SourceType  string       `json:"sourceType"`
	SourceRef   string       `json:"sourceRef"`
	CreatedAt   int64        `json:"createdAt"`
	CompletedAt int64        `json:"completedAt"`
	Attachments []Attachment `json:"attachments"`
}

// Summary holds a filtered list of todo items alongside aggregate counts.
type Summary struct {
	Items     []Item `json:"items"`
	TodoCount int    `json:"todoCount"`
	DoneCount int    `json:"doneCount"`
}

// DeletedSnapshot captures a deleted Item and the raw bytes of all Managed screenshot files
// so Undo (⌘Z / Ctrl+Z) can perform a lossless restore.
type DeletedSnapshot struct {
	Item         Item              `json:"item"`
	ManagedFiles map[string][]byte `json:"managedFiles,omitempty"`
}

type cachedItem struct {
	item        Item
	titleTokens pinyin.Tokens
	noteTokens  pinyin.Tokens
	attTokens   pinyin.Tokens
}

type todoSnapshot struct {
	items     []cachedItem
	idxByID   map[string]int
	todoCount int
	doneCount int
}

type mediaRegEntry struct {
	target string
	url    string
}

// Service manages todo items, attachments, clipboard capture, and physical isolation
// between managed screenshot copies and external user files.
type Service struct {
	st         *store.Store
	mediaSrv   *media.Server
	mu         sync.Mutex
	mirror     *snapcache.Mirror[*todoSnapshot]
	onOpenFunc atomic.Pointer[func()]

	clipMu sync.RWMutex
	clip   ClipboardReader

	mediaRegMu sync.RWMutex
	mediaRegs  map[string]mediaRegEntry
}

// New creates a todo Service. An optional custom ClipboardReader may be supplied;
// when omitted or nil, MyGoClipboard is used.
func New(st *store.Store, mediaSrv *media.Server, clip ...ClipboardReader) *Service {
	var reader ClipboardReader = MyGoClipboard{}
	if len(clip) > 0 && clip[0] != nil {
		reader = clip[0]
	}
	s := &Service{
		st:        st,
		mediaSrv:  mediaSrv,
		clip:      reader,
		mediaRegs: make(map[string]mediaRegEntry),
	}
	var genFn func() uint64
	if st != nil {
		genFn = st.CommitGen
	}
	s.mirror = snapcache.NewMirror(genFn, s.buildSnapshot)
	return s
}

// SetClipboardReader replaces the active ClipboardReader (defaulting to MyGoClipboard when nil).
func (s *Service) SetClipboardReader(r ClipboardReader) {
	if r == nil {
		r = MyGoClipboard{}
	}
	s.clipMu.Lock()
	s.clip = r
	s.clipMu.Unlock()
}

func (s *Service) getClipboard() ClipboardReader {
	s.clipMu.RLock()
	r := s.clip
	s.clipMu.RUnlock()
	if r == nil {
		return MyGoClipboard{}
	}
	return r
}

// SetOnOpenAction registers an optional callback invoked after successfully opening or revealing an attachment.
func (s *Service) SetOnOpenAction(fn func()) {
	if fn == nil {
		s.onOpenFunc.Store(nil)
		return
	}
	cb := fn
	s.onOpenFunc.Store(&cb)
}

func (s *Service) fireOnOpen() {
	if ptr := s.onOpenFunc.Load(); ptr != nil && *ptr != nil {
		(*ptr)()
	}
}

// PeekClipboard reads and normalizes clipboard content according to the strict priority hierarchy:
//  0. Sensitive == true -> empty ClipboardData{};
//  1. Non-empty local file list (Files);
//  2. Non-empty plain text / URL (strings.TrimSpace(Text) != ""), discarding any auxiliary preview bitmap;
//  3. Pure screenshot PNG bitmap (len(ImagePNG) > 0 && strings.TrimSpace(Text) == "").
func (s *Service) PeekClipboard() (ClipboardData, error) {
	raw, err := s.getClipboard().Read()
	if err != nil {
		return ClipboardData{}, err
	}
	if raw.Sensitive {
		return ClipboardData{}, nil
	}

	files := sanitizeClipboardFiles(raw.Files)
	if len(files) > 0 {
		return ClipboardData{Files: files}, nil
	}

	if strings.TrimSpace(raw.Text) != "" {
		return ClipboardData{Text: raw.Text}, nil
	}

	if len(raw.ImagePNG) > 0 {
		return ClipboardData{ImagePNG: slices.Clone(raw.ImagePNG)}, nil
	}

	return ClipboardData{}, nil
}

// AddFromClipboard creates a new todo item from the current clipboard following PeekClipboard's priority order.
func (s *Service) AddFromClipboard(customNote string) (Item, error) {
	if s == nil || s.st == nil {
		return Item{}, errors.New("待办存储未初始化")
	}

	clip, err := s.PeekClipboard()
	if err != nil {
		return Item{}, err
	}

	note := strings.TrimSpace(customNote)

	// Priority 1: Local files.
	if len(clip.Files) > 0 {
		return s.AddFiles(clip.Files, "", note)
	}

	// Priority 2: Plain text or URL (always wins over accompanying rich-text preview images).
	if trimmedText := strings.TrimSpace(clip.Text); trimmedText != "" {
		if netutil.IsValidHTTPURL(trimmedText) {
			todoID, uErr := s.CreateTodoWithURL(trimmedText, note, "clipboard", trimmedText, deriveURLLabel(trimmedText), trimmedText)
			if uErr != nil {
				return Item{}, uErr
			}
			return s.Get(todoID)
		}

		title, extraBody := splitTextTitleAndBody(trimmedText)
		mergedNote := mergeNotes(extraBody, note)
		urls := deduplicateURLs(netutil.ExtractURLs(trimmedText))

		s.mu.Lock()
		now := time.Now().UnixMilli()
		todoID := newID("td")
		txErr := s.st.WithTx(func(tx *sql.Tx) error {
			if _, execErr := tx.Exec(
				`INSERT INTO todos (id, title, note, status, source_type, source_ref, created_at, completed_at)
				 VALUES (?, ?, ?, ?, 'clipboard', '', ?, 0)`,
				todoID, title, mergedNote, StatusTodo, now,
			); execErr != nil {
				return execErr
			}
			for i, u := range urls {
				attID := newID("att")
				if _, execErr := tx.Exec(
					`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
					 VALUES (?, ?, ?, ?, ?, 0, ?)`,
					attID, todoID, KindURL, deriveURLLabel(u), u, now+int64(i),
				); execErr != nil {
					return execErr
				}
			}
			return nil
		})
		s.mu.Unlock()

		if txErr != nil {
			return Item{}, fmt.Errorf("保存剪贴板文本待办失败: %w", txErr)
		}
		return s.Get(todoID)
	}

	// Priority 3: Pure screenshot bitmap -> stored as a Managed PNG inside st.AttachmentsDir().
	if len(clip.ImagePNG) > 0 {
		s.mu.Lock()
		now := time.Now().UnixMilli()
		todoID := newID("td")
		attID := newID("att")
		dstPath, writeErr := s.writeManagedPNG(attID, clip.ImagePNG)
		if writeErr != nil {
			s.mu.Unlock()
			return Item{}, writeErr
		}

		title := "剪贴板截图"
		label := "剪贴板截图.png"
		txErr := s.st.WithTx(func(tx *sql.Tx) error {
			if _, execErr := tx.Exec(
				`INSERT INTO todos (id, title, note, status, source_type, source_ref, created_at, completed_at)
				 VALUES (?, ?, ?, ?, 'clipboard', '', ?, 0)`,
				todoID, title, note, StatusTodo, now,
			); execErr != nil {
				return execErr
			}
			if _, execErr := tx.Exec(
				`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
				 VALUES (?, ?, ?, ?, ?, 1, ?)`,
				attID, todoID, KindImage, label, dstPath, now,
			); execErr != nil {
				return execErr
			}
			return nil
		})
		if txErr != nil {
			_ = os.Remove(dstPath)
			s.mu.Unlock()
			return Item{}, fmt.Errorf("保存剪贴板截图待办失败: %w", txErr)
		}
		_ = s.ensureMediaRegistered(attID, dstPath)
		s.mu.Unlock()

		return s.Get(todoID)
	}

	return Item{}, ErrEmptyClipboard
}

// Add creates a plain todo item without attachments.
func (s *Service) Add(title, note, sourceType, sourceRef string) (Item, error) {
	if s == nil || s.st == nil {
		return Item{}, errors.New("待办存储未初始化")
	}
	cleanTitle := strings.TrimSpace(strings.ToValidUTF8(title, ""))
	if cleanTitle == "" {
		return Item{}, fmt.Errorf("%w: 待办标题不能为空", ErrInvalidInput)
	}
	cleanNote := strings.TrimSpace(strings.ToValidUTF8(note, ""))
	cleanSourceType := strings.TrimSpace(sourceType)
	if cleanSourceType == "" {
		cleanSourceType = "manual"
	}
	cleanSourceRef := strings.TrimSpace(sourceRef)

	s.mu.Lock()
	now := time.Now().UnixMilli()
	id := newID("td")
	_, err := s.st.ExecWrite(
		`INSERT INTO todos (id, title, note, status, source_type, source_ref, created_at, completed_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
		id, cleanTitle, cleanNote, StatusTodo, cleanSourceType, cleanSourceRef, now,
	)
	s.mu.Unlock()
	if err != nil {
		return Item{}, fmt.Errorf("创建待办失败: %w", err)
	}
	return s.Get(id)
}

// AddFiles creates a todo item and mounts external local paths onto it.
// External image files (.png/.jpg/.jpeg/.gif/.webp/.bmp) receive KindImage and a whitelisted
// media PreviewURL for thumbnails/lightbox, while Managed is strictly kept false.
func (s *Service) AddFiles(paths []string, title, note string) (Item, error) {
	if s == nil || s.st == nil {
		return Item{}, errors.New("待办存储未初始化")
	}

	type resolvedFile struct {
		cleanPath string
		label     string
		kind      string
	}
	resolved := make([]resolvedFile, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))

	for _, raw := range paths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if hasControlChar(trimmed) {
			return Item{}, fmt.Errorf("%w: 文件路径包含非法控制字符", ErrInvalidInput)
		}
		absPath, err := filepath.Abs(filepath.Clean(trimmed))
		if err != nil {
			return Item{}, fmt.Errorf("解析文件路径失败: %w", err)
		}
		if _, dup := seen[absPath]; dup {
			continue
		}
		fi, err := os.Stat(absPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return Item{}, fmt.Errorf("目标文件不存在: %w", err)
			}
			return Item{}, fmt.Errorf("无法访问目标文件: %w", err)
		}
		seen[absPath] = struct{}{}

		kind := KindFile
		if !fi.IsDir() && isSupportedImagePath(absPath) {
			kind = KindImage
		}
		resolved = append(resolved, resolvedFile{
			cleanPath: absPath,
			label:     filepath.Base(absPath),
			kind:      kind,
		})
	}

	if len(resolved) == 0 {
		return Item{}, fmt.Errorf("%w: 未提供有效的文件路径", ErrInvalidInput)
	}

	cleanTitle := strings.TrimSpace(strings.ToValidUTF8(title, ""))
	if cleanTitle == "" {
		if len(resolved) == 1 {
			cleanTitle = resolved[0].label
		} else {
			cleanTitle = fmt.Sprintf("%s 等 %d 个文件", resolved[0].label, len(resolved))
		}
	}
	cleanNote := strings.TrimSpace(strings.ToValidUTF8(note, ""))

	s.mu.Lock()
	now := time.Now().UnixMilli()
	todoID := newID("td")
	attIDs := make([]string, len(resolved))
	for i := range resolved {
		attIDs[i] = newID("att")
	}

	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		if _, execErr := tx.Exec(
			`INSERT INTO todos (id, title, note, status, source_type, source_ref, created_at, completed_at)
			 VALUES (?, ?, ?, ?, 'file', ?, ?, 0)`,
			todoID, cleanTitle, cleanNote, StatusTodo, resolved[0].cleanPath, now,
		); execErr != nil {
			return execErr
		}
		for i, rf := range resolved {
			// Managed is unconditionally 0 (false) for all external user files.
			if _, execErr := tx.Exec(
				`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
				 VALUES (?, ?, ?, ?, ?, 0, ?)`,
				attIDs[i], todoID, rf.kind, rf.label, rf.cleanPath, now+int64(i),
			); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if txErr == nil {
		for i, rf := range resolved {
			if rf.kind == KindImage {
				_ = s.ensureMediaRegistered(attIDs[i], rf.cleanPath)
			}
		}
	}
	s.mu.Unlock()

	if txErr != nil {
		return Item{}, fmt.Errorf("创建文件待办失败: %w", txErr)
	}
	return s.Get(todoID)
}

// AttachPath mounts an existing external local file or folder onto todoID.
// Supported image extensions automatically receive KindImage and a PreviewURL, with Managed strictly false.
func (s *Service) AttachPath(todoID, path string) (Attachment, error) {
	if s == nil || s.st == nil {
		return Attachment{}, errors.New("待办存储未初始化")
	}
	tID := strings.TrimSpace(todoID)
	if tID == "" {
		return Attachment{}, ErrTodoNotFound
	}
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" || hasControlChar(trimmedPath) {
		return Attachment{}, fmt.Errorf("%w: 附件路径无效", ErrInvalidInput)
	}
	cleanPath, err := filepath.Abs(filepath.Clean(trimmedPath))
	if err != nil {
		return Attachment{}, fmt.Errorf("解析附件路径失败: %w", err)
	}
	fi, err := os.Stat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Attachment{}, fmt.Errorf("目标附件文件不存在: %w", err)
		}
		return Attachment{}, fmt.Errorf("无法访问目标附件文件: %w", err)
	}

	kind := KindFile
	if !fi.IsDir() && isSupportedImagePath(cleanPath) {
		kind = KindImage
	}
	label := filepath.Base(cleanPath)
	attID := newID("att")
	now := time.Now().UnixMilli()

	s.mu.Lock()
	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		if err := ensureTodoExistsInTx(tx, tID); err != nil {
			return err
		}
		_, execErr := tx.Exec(
			`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
			 VALUES (?, ?, ?, ?, ?, 0, ?)`,
			attID, tID, kind, label, cleanPath, now,
		)
		return execErr
	})
	var previewURL string
	if txErr == nil && kind == KindImage {
		previewURL = s.ensureMediaRegistered(attID, cleanPath)
	}
	s.mu.Unlock()

	if txErr != nil {
		return Attachment{}, txErr
	}
	return Attachment{
		ID:         attID,
		TodoID:     tID,
		Kind:       kind,
		Label:      label,
		Target:     cleanPath,
		PreviewURL: previewURL,
		Managed:    false,
		Missing:    false,
		CreatedAt:  now,
	}, nil
}

// AttachImageBytes writes raw screenshot PNG bytes into st.AttachmentsDir() as an isolated managed copy
// (Managed = true) and registers its loopback media PreviewURL.
func (s *Service) AttachImageBytes(todoID, label string, pngBytes []byte) (Attachment, error) {
	if s == nil || s.st == nil {
		return Attachment{}, errors.New("待办存储未初始化")
	}
	tID := strings.TrimSpace(todoID)
	if tID == "" {
		return Attachment{}, ErrTodoNotFound
	}
	if len(pngBytes) == 0 {
		return Attachment{}, fmt.Errorf("%w: 截图数据不能为空", ErrInvalidInput)
	}

	cleanLabel := strings.TrimSpace(strings.ToValidUTF8(label, ""))
	if cleanLabel == "" {
		cleanLabel = "剪贴板截图.png"
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check todo existence before writing to disk to avoid unnecessary disk churn on invalid IDs.
	var exists int
	if err := s.st.QueryRow(`SELECT 1 FROM todos WHERE id = ?`, tID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Attachment{}, ErrTodoNotFound
		}
		return Attachment{}, err
	}

	attID := newID("att")
	dstPath, err := s.writeManagedPNG(attID, pngBytes)
	if err != nil {
		return Attachment{}, err
	}

	now := time.Now().UnixMilli()
	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		if err := ensureTodoExistsInTx(tx, tID); err != nil {
			return err
		}
		_, execErr := tx.Exec(
			`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
			 VALUES (?, ?, ?, ?, ?, 1, ?)`,
			attID, tID, KindImage, cleanLabel, dstPath, now,
		)
		return execErr
	})
	if txErr != nil {
		_ = os.Remove(dstPath)
		return Attachment{}, txErr
	}

	previewURL := s.ensureMediaRegistered(attID, dstPath)
	return Attachment{
		ID:         attID,
		TodoID:     tID,
		Kind:       KindImage,
		Label:      cleanLabel,
		Target:     dstPath,
		PreviewURL: previewURL,
		Managed:    true,
		Missing:    false,
		CreatedAt:  now,
	}, nil
}

// AttachURL validates rawURL via netutil.IsValidHTTPURL and attaches it to todoID.
func (s *Service) AttachURL(todoID, label, rawURL string) (Attachment, error) {
	if s == nil || s.st == nil {
		return Attachment{}, errors.New("待办存储未初始化")
	}
	tID := strings.TrimSpace(todoID)
	if tID == "" {
		return Attachment{}, ErrTodoNotFound
	}
	cleanURL := strings.TrimSpace(rawURL)
	if !netutil.IsValidHTTPURL(cleanURL) {
		return Attachment{}, netutil.ErrInvalidHTTPURL
	}

	cleanLabel := strings.TrimSpace(strings.ToValidUTF8(label, ""))
	if cleanLabel == "" {
		cleanLabel = deriveURLLabel(cleanURL)
	}

	attID := newID("att")
	now := time.Now().UnixMilli()

	s.mu.Lock()
	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		if err := ensureTodoExistsInTx(tx, tID); err != nil {
			return err
		}
		_, execErr := tx.Exec(
			`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
			 VALUES (?, ?, ?, ?, ?, 0, ?)`,
			attID, tID, KindURL, cleanLabel, cleanURL, now,
		)
		return execErr
	})
	s.mu.Unlock()

	if txErr != nil {
		return Attachment{}, txErr
	}
	return Attachment{
		ID:        attID,
		TodoID:    tID,
		Kind:      KindURL,
		Label:     cleanLabel,
		Target:    cleanURL,
		Managed:   false,
		Missing:   false,
		CreatedAt: now,
	}, nil
}

// Toggle flips a todo item between StatusTodo and StatusDone.
func (s *Service) Toggle(id string) (Item, error) {
	if s == nil || s.st == nil {
		return Item{}, errors.New("待办存储未初始化")
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return Item{}, ErrTodoNotFound
	}

	s.mu.Lock()
	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		var curStatus string
		if err := tx.QueryRow(`SELECT status FROM todos WHERE id = ?`, cleanID).Scan(&curStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrTodoNotFound
			}
			return err
		}
		nextStatus := StatusDone
		completedAt := time.Now().UnixMilli()
		if curStatus == StatusDone {
			nextStatus = StatusTodo
			completedAt = 0
		}
		_, err := tx.Exec(
			`UPDATE todos SET status = ?, completed_at = ? WHERE id = ?`,
			nextStatus, completedAt, cleanID,
		)
		return err
	})
	s.mu.Unlock()

	if txErr != nil {
		return Item{}, txErr
	}
	return s.Get(cleanID)
}

// UpdateText updates the title and note of an existing todo item.
func (s *Service) UpdateText(id, title, note string) (Item, error) {
	if s == nil || s.st == nil {
		return Item{}, errors.New("待办存储未初始化")
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return Item{}, ErrTodoNotFound
	}
	cleanTitle := strings.TrimSpace(strings.ToValidUTF8(title, ""))
	if cleanTitle == "" {
		return Item{}, fmt.Errorf("%w: 待办标题不能为空", ErrInvalidInput)
	}
	cleanNote := strings.TrimSpace(strings.ToValidUTF8(note, ""))

	s.mu.Lock()
	res, err := s.st.ExecWrite(
		`UPDATE todos SET title = ?, note = ? WHERE id = ?`,
		cleanTitle, cleanNote, cleanID,
	)
	s.mu.Unlock()
	if err != nil {
		return Item{}, fmt.Errorf("更新待办内容失败: %w", err)
	}
	if affected, aErr := res.RowsAffected(); aErr == nil && affected == 0 {
		return Item{}, ErrTodoNotFound
	}
	return s.Get(cleanID)
}

// RemoveAttachment detaches attachmentID from todoID, unregistering its media route and
// deleting the underlying file ONLY if it is a managed screenshot inside st.AttachmentsDir().
func (s *Service) RemoveAttachment(todoID, attachmentID string) error {
	if s == nil || s.st == nil {
		return errors.New("待办存储未初始化")
	}
	tID := strings.TrimSpace(todoID)
	aID := strings.TrimSpace(attachmentID)
	if tID == "" || aID == "" {
		return ErrAttachmentNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var target string
	var managedInt int
	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		if err := tx.QueryRow(
			`SELECT target, managed FROM todo_attachments WHERE id = ? AND todo_id = ?`,
			aID, tID,
		).Scan(&target, &managedInt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrAttachmentNotFound
			}
			return err
		}
		_, err := tx.Exec(`DELETE FROM todo_attachments WHERE id = ? AND todo_id = ?`, aID, tID)
		return err
	})
	if txErr != nil {
		return txErr
	}

	s.unregisterMedia(aID)
	if managedInt != 0 && s.isManagedAttachmentPath(target) {
		_ = os.Remove(target)
	}
	return nil
}

// Delete removes todo id from SQLite and returns a DeletedSnapshot capable of full undo recovery.
// Only managed screenshot copies strictly verified inside st.AttachmentsDir() are backed up and deleted from disk;
// external user files are never removed under any circumstance.
func (s *Service) Delete(id string) (DeletedSnapshot, error) {
	if s == nil || s.st == nil {
		return DeletedSnapshot{}, errors.New("待办存储未初始化")
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return DeletedSnapshot{}, ErrTodoNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	item, err := s.queryItemDirect(cleanID)
	if err != nil {
		return DeletedSnapshot{}, err
	}

	managedBackups := make(map[string][]byte)
	var managedTargetsToRemove []string

	for i := range item.Attachments {
		att := &item.Attachments[i]
		if att.Managed && s.isManagedAttachmentPath(att.Target) {
			if data, readErr := os.ReadFile(att.Target); readErr == nil {
				managedBackups[att.ID] = data
			}
			managedTargetsToRemove = append(managedTargetsToRemove, att.Target)
		}
	}

	res, err := s.st.ExecWrite(`DELETE FROM todos WHERE id = ?`, cleanID)
	if err != nil {
		return DeletedSnapshot{}, fmt.Errorf("删除待办失败: %w", err)
	}
	if affected, aErr := res.RowsAffected(); aErr == nil && affected == 0 {
		return DeletedSnapshot{}, ErrTodoNotFound
	}

	for i := range item.Attachments {
		s.unregisterMedia(item.Attachments[i].ID)
	}
	for _, p := range managedTargetsToRemove {
		if s.isManagedAttachmentPath(p) {
			_ = os.Remove(p)
		}
	}

	if len(managedBackups) == 0 {
		managedBackups = nil
	}
	return DeletedSnapshot{
		Item:         item,
		ManagedFiles: managedBackups,
	}, nil
}

// Restore recreates a previously deleted todo item from snap, writing backed-up managed screenshot
// bytes back into st.AttachmentsDir(), re-registering PreviewURLs, and strictly enforcing
// Managed = isManagedAttachmentPath(target) so external user files can never be promoted to Managed.
func (s *Service) Restore(snap DeletedSnapshot) (Item, error) {
	if s == nil || s.st == nil {
		return Item{}, errors.New("待办存储未初始化")
	}
	item := snap.Item
	cleanID := strings.TrimSpace(item.ID)
	cleanTitle := strings.TrimSpace(strings.ToValidUTF8(item.Title, ""))
	if cleanID == "" || cleanTitle == "" {
		return Item{}, fmt.Errorf("%w: 快照数据不完整", ErrInvalidInput)
	}

	status := item.Status
	if status != StatusTodo && status != StatusDone {
		status = StatusTodo
	}
	sourceType := strings.TrimSpace(item.SourceType)
	if sourceType == "" {
		sourceType = "manual"
	}
	createdAt := item.CreatedAt
	if createdAt <= 0 {
		createdAt = time.Now().UnixMilli()
	}

	s.mu.Lock()

	type restoredAtt struct {
		id        string
		kind      string
		label     string
		target    string
		managed   bool
		createdAt int64
	}

	prepared := make([]restoredAtt, 0, len(item.Attachments))
	var newlyWrittenFiles []string

	cleanupWritten := func() {
		for _, p := range newlyWrittenFiles {
			if s.isManagedAttachmentPath(p) {
				_ = os.Remove(p)
			}
		}
	}

	for i, att := range item.Attachments {
		attID := strings.TrimSpace(att.ID)
		if attID == "" {
			attID = newID("att")
		}
		target := strings.TrimSpace(att.Target)
		if target == "" || hasControlChar(target) {
			cleanupWritten()
			s.mu.Unlock()
			return Item{}, fmt.Errorf("%w: 附件目标路径无效", ErrInvalidInput)
		}

		// Reconstruct managed screenshot inside AttachmentsDir() when raw backup bytes exist.
		if data, hasBackup := snap.ManagedFiles[att.ID]; hasBackup && len(data) > 0 && s.isManagedAttachmentPath(target) {
			baseName := filepath.Base(target)
			safeDst := filepath.Join(s.st.AttachmentsDir(), baseName)
			if !s.isManagedAttachmentPath(safeDst) {
				cleanupWritten()
				s.mu.Unlock()
				return Item{}, fmt.Errorf("%w: 托管截图恢复路径越界", ErrInvalidInput)
			}
			if err := writeManagedBytesToPath(safeDst, data); err != nil {
				cleanupWritten()
				s.mu.Unlock()
				return Item{}, err
			}
			newlyWrittenFiles = append(newlyWrittenFiles, safeDst)
			target = safeDst
		}

		// Enforce the ironclad rule: an attachment is Managed ONLY if its path resides strictly inside AttachmentsDir()
		// and it was a managed screenshot (never promoting an external path to Managed = true).
		isInsideManagedDir := s.isManagedAttachmentPath(target)
		managed := att.Managed && isInsideManagedDir

		attCreated := att.CreatedAt
		if attCreated <= 0 {
			attCreated = createdAt + int64(i)
		}
		label := strings.TrimSpace(att.Label)
		if label == "" {
			if att.Kind == KindURL {
				label = deriveURLLabel(target)
			} else {
				label = filepath.Base(target)
			}
		}

		prepared = append(prepared, restoredAtt{
			id:        attID,
			kind:      att.Kind,
			label:     label,
			target:    target,
			managed:   managed,
			createdAt: attCreated,
		})
	}

	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		if _, execErr := tx.Exec(
			`INSERT INTO todos (id, title, note, status, source_type, source_ref, created_at, completed_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
				title = excluded.title,
				note = excluded.note,
				status = excluded.status,
				source_type = excluded.source_type,
				source_ref = excluded.source_ref,
				created_at = excluded.created_at,
				completed_at = excluded.completed_at`,
			cleanID,
			cleanTitle,
			strings.TrimSpace(item.Note),
			status,
			sourceType,
			strings.TrimSpace(item.SourceRef),
			createdAt,
			item.CompletedAt,
		); execErr != nil {
			return execErr
		}

		if _, delErr := tx.Exec(`DELETE FROM todo_attachments WHERE todo_id = ?`, cleanID); delErr != nil {
			return delErr
		}

		for _, pa := range prepared {
			managedInt := 0
			if pa.managed && s.isManagedAttachmentPath(pa.target) {
				managedInt = 1
			}
			if _, insErr := tx.Exec(
				`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				pa.id, cleanID, pa.kind, pa.label, pa.target, managedInt, pa.createdAt,
			); insErr != nil {
				return insErr
			}
		}
		return nil
	})
	if txErr != nil {
		cleanupWritten()
		s.mu.Unlock()
		return Item{}, fmt.Errorf("恢复待办失败: %w", txErr)
	}

	for _, pa := range prepared {
		if pa.kind == KindImage {
			_ = s.ensureMediaRegistered(pa.id, pa.target)
		}
	}
	s.mu.Unlock()

	return s.Get(cleanID)
}

// CreateTodoWithURL atomically creates a todo item with a validated HTTP(S) URL attachment
// (bridging favorites -> todo conversion).
func (s *Service) CreateTodoWithURL(title, note, sourceType, sourceRef, urlLabel, targetURL string) (string, error) {
	if s == nil || s.st == nil {
		return "", errors.New("待办存储未初始化")
	}
	cleanURL := strings.TrimSpace(targetURL)
	if !netutil.IsValidHTTPURL(cleanURL) {
		return "", netutil.ErrInvalidHTTPURL
	}

	cleanLabel := strings.TrimSpace(strings.ToValidUTF8(urlLabel, ""))
	if cleanLabel == "" {
		cleanLabel = deriveURLLabel(cleanURL)
	}
	cleanTitle := strings.TrimSpace(strings.ToValidUTF8(title, ""))
	if cleanTitle == "" {
		cleanTitle = cleanLabel
	}
	cleanNote := strings.TrimSpace(strings.ToValidUTF8(note, ""))
	cleanSourceType := strings.TrimSpace(sourceType)
	if cleanSourceType == "" {
		cleanSourceType = "url"
	}
	cleanSourceRef := strings.TrimSpace(sourceRef)

	todoID := newID("td")
	attID := newID("att")
	now := time.Now().UnixMilli()

	s.mu.Lock()
	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		if _, execErr := tx.Exec(
			`INSERT INTO todos (id, title, note, status, source_type, source_ref, created_at, completed_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
			todoID, cleanTitle, cleanNote, StatusTodo, cleanSourceType, cleanSourceRef, now,
		); execErr != nil {
			return execErr
		}
		if _, execErr := tx.Exec(
			`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
			 VALUES (?, ?, ?, ?, ?, 0, ?)`,
			attID, todoID, KindURL, cleanLabel, cleanURL, now,
		); execErr != nil {
			return execErr
		}
		return nil
	})
	s.mu.Unlock()

	if txErr != nil {
		return "", fmt.Errorf("创建链接待办失败: %w", txErr)
	}
	return todoID, nil
}

// CreateTodoFromPlugin creates a todo item on behalf of pluginID with optional [3]string{kind, label, target}
// attachments. Plugin-supplied local paths never receive Managed = true, non-image extensions are never
// registered as KindImage on the media server, and all URLs must pass netutil.IsValidHTTPURL.
func (s *Service) CreateTodoFromPlugin(pluginID, title, note string, attachments [][3]string) (string, error) {
	if s == nil || s.st == nil {
		return "", errors.New("待办存储未初始化")
	}
	cleanPluginID := strings.TrimSpace(pluginID)
	if cleanPluginID == "" || hasControlChar(cleanPluginID) {
		return "", fmt.Errorf("%w: 插件标识无效", ErrInvalidInput)
	}
	cleanTitle := strings.TrimSpace(strings.ToValidUTF8(title, ""))
	if cleanTitle == "" {
		return "", fmt.Errorf("%w: 待办标题不能为空", ErrInvalidInput)
	}
	cleanNote := strings.TrimSpace(strings.ToValidUTF8(note, ""))

	type validatedPluginAtt struct {
		id     string
		kind   string
		label  string
		target string
	}
	validated := make([]validatedPluginAtt, 0, len(attachments))

	for _, rawAtt := range attachments {
		rawKind := strings.ToLower(strings.TrimSpace(rawAtt[0]))
		rawLabel := strings.TrimSpace(strings.ToValidUTF8(rawAtt[1], ""))
		rawTarget := strings.TrimSpace(rawAtt[2])
		if rawTarget == "" || hasControlChar(rawTarget) {
			return "", fmt.Errorf("%w: 插件附件目标无效", ErrInvalidInput)
		}

		switch rawKind {
		case KindURL:
			if !netutil.IsValidHTTPURL(rawTarget) {
				return "", netutil.ErrInvalidHTTPURL
			}
			if rawLabel == "" {
				rawLabel = deriveURLLabel(rawTarget)
			}
			validated = append(validated, validatedPluginAtt{
				id:     newID("att"),
				kind:   KindURL,
				label:  rawLabel,
				target: rawTarget,
			})
		case KindFile, KindImage:
			if looksLikeDisallowedURI(rawTarget) {
				return "", fmt.Errorf("%w: 非法本地文件路径 %q", ErrInvalidInput, rawTarget)
			}
			absPath, err := filepath.Abs(filepath.Clean(rawTarget))
			if err != nil {
				return "", fmt.Errorf("解析插件附件路径失败: %w", err)
			}
			kind := KindFile
			if isSupportedImagePath(absPath) {
				if fi, statErr := os.Stat(absPath); statErr != nil || !fi.IsDir() {
					kind = KindImage
				}
			}
			if rawLabel == "" {
				rawLabel = filepath.Base(absPath)
			}
			validated = append(validated, validatedPluginAtt{
				id:     newID("att"),
				kind:   kind,
				label:  rawLabel,
				target: absPath,
			})
		default:
			return "", fmt.Errorf("%w: 不支持的附件类型 %q", ErrInvalidInput, rawAtt[0])
		}
	}

	todoID := newID("td")
	now := time.Now().UnixMilli()

	s.mu.Lock()
	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		if _, execErr := tx.Exec(
			`INSERT INTO todos (id, title, note, status, source_type, source_ref, created_at, completed_at)
			 VALUES (?, ?, ?, ?, 'plugin', ?, ?, 0)`,
			todoID, cleanTitle, cleanNote, StatusTodo, cleanPluginID, now,
		); execErr != nil {
			return execErr
		}
		for i, va := range validated {
			// Plugin-supplied paths are strictly unmanaged (managed = 0).
			if _, execErr := tx.Exec(
				`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at)
				 VALUES (?, ?, ?, ?, ?, 0, ?)`,
				va.id, todoID, va.kind, va.label, va.target, now+int64(i),
			); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if txErr == nil {
		for _, va := range validated {
			if va.kind == KindImage {
				_ = s.ensureMediaRegistered(va.id, va.target)
			}
		}
	}
	s.mu.Unlock()

	if txErr != nil {
		return "", fmt.Errorf("插件创建待办失败: %w", txErr)
	}
	return todoID, nil
}

// Get returns a single hydrated Item by ID.
func (s *Service) Get(id string) (Item, error) {
	if s == nil || s.st == nil {
		return Item{}, errors.New("待办存储未初始化")
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return Item{}, ErrTodoNotFound
	}
	snap, _, err := s.mirror.Load()
	if err != nil {
		return Item{}, err
	}
	idx, ok := snap.idxByID[cleanID]
	if !ok {
		return Item{}, ErrTodoNotFound
	}
	return s.hydrateItem(snap.items[idx].item), nil
}

// List filters todo items by filterStatus ("" / "all" / "todo" / "done") and Chinese/pinyin query,
// utilizing snapcache.Mirror + pinyin.MatchTokens while checking local attachment existence in real time.
func (s *Service) List(filterStatus, query string) (Summary, error) {
	if s == nil || s.st == nil {
		return Summary{Items: []Item{}}, nil
	}
	snap, _, err := s.mirror.Load()
	if err != nil {
		return Summary{}, err
	}

	normStatus := strings.ToLower(strings.TrimSpace(filterStatus))
	if normStatus == "all" {
		normStatus = ""
	}
	trimmedQuery := strings.TrimSpace(query)

	if trimmedQuery == "" {
		items := make([]Item, 0, len(snap.items))
		for i := range snap.items {
			it := &snap.items[i].item
			if normStatus != "" && it.Status != normStatus {
				continue
			}
			items = append(items, s.hydrateItem(*it))
		}
		return Summary{
			Items:     items,
			TodoCount: snap.todoCount,
			DoneCount: snap.doneCount,
		}, nil
	}

	qParts := prepareMultiQueries(trimmedQuery)
	type scoredTodo struct {
		idx   int
		score int
	}
	var matched []scoredTodo
	todoCount := 0
	doneCount := 0

	for i := range snap.items {
		ci := &snap.items[i]
		score, ok := matchAllQueries(qParts,
			weightedTokens{tok: ci.titleTokens, bonus: 40},
			weightedTokens{tok: ci.attTokens, bonus: 15},
			weightedTokens{tok: ci.noteTokens, bonus: 0},
		)
		if !ok {
			continue
		}
		if ci.item.Status == StatusDone {
			doneCount++
		} else {
			todoCount++
		}
		if normStatus != "" && ci.item.Status != normStatus {
			continue
		}
		matched = append(matched, scoredTodo{idx: i, score: score})
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].score != matched[j].score {
			return matched[i].score > matched[j].score
		}
		ii := &snap.items[matched[i].idx].item
		ij := &snap.items[matched[j].idx].item
		if ii.Status != ij.Status {
			return ii.Status == StatusTodo
		}
		return matched[i].idx < matched[j].idx
	})

	items := make([]Item, len(matched))
	for i, m := range matched {
		items[i] = s.hydrateItem(snap.items[m.idx].item)
	}
	return Summary{
		Items:     items,
		TodoCount: todoCount,
		DoneCount: doneCount,
	}, nil
}

// OpenAttachment opens att via osopen (browser for validated HTTP/HTTPS URLs, OS default app for local files/images).
func (s *Service) OpenAttachment(att Attachment) error {
	var err error
	switch att.Kind {
	case KindURL:
		err = osopen.OpenURL(att.Target)
	case KindFile, KindImage:
		if looksLikeDisallowedURI(att.Target) {
			return osopen.ErrInvalidPath
		}
		err = osopen.OpenPath(att.Target)
	default:
		return fmt.Errorf("%w: 不支持的附件类型 %q", ErrInvalidInput, att.Kind)
	}
	if err != nil {
		return err
	}
	s.fireOnOpen()
	return nil
}

// RevealAttachment reveals a local file or image attachment in Finder / Explorer / file manager.
func (s *Service) RevealAttachment(att Attachment) error {
	switch att.Kind {
	case KindFile, KindImage:
		if looksLikeDisallowedURI(att.Target) {
			return osopen.ErrInvalidPath
		}
		if err := osopen.RevealPath(att.Target); err != nil {
			return err
		}
		s.fireOnOpen()
		return nil
	case KindURL:
		return errors.New("网页链接不支持在本地文件夹中定位")
	default:
		return fmt.Errorf("%w: 不支持的附件类型 %q", ErrInvalidInput, att.Kind)
	}
}

// isManagedAttachmentPath strictly verifies via filepath.Rel(st.AttachmentsDir(), cleanPath)
// that rawPath points to a non-directory, non-symlink file inside st.AttachmentsDir() with zero ".." traversal.
func (s *Service) isManagedAttachmentPath(rawPath string) bool {
	if s == nil || s.st == nil {
		return false
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || hasControlChar(trimmed) {
		return false
	}
	baseDir := strings.TrimSpace(s.st.AttachmentsDir())
	if baseDir == "" {
		return false
	}
	absBase, err := filepath.Abs(filepath.Clean(baseDir))
	if err != nil {
		return false
	}
	cleanPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, cleanPath)
	if err != nil {
		return false
	}
	if rel == "" || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) ||
		strings.HasPrefix(rel, "../") ||
		strings.HasPrefix(rel, `..\`) {
		return false
	}
	if fi, lErr := os.Lstat(cleanPath); lErr == nil {
		if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

func (s *Service) writeManagedPNG(attID string, pngBytes []byte) (string, error) {
	attDir := s.st.AttachmentsDir()
	if err := os.MkdirAll(attDir, 0o755); err != nil {
		return "", fmt.Errorf("准备托管截图目录失败: %w", err)
	}
	dstPath := filepath.Join(attDir, attID+".png")
	if !s.isManagedAttachmentPath(dstPath) {
		return "", fmt.Errorf("%w: 托管截图路径无效", ErrInvalidInput)
	}
	if err := writeManagedBytesExclusive(dstPath, pngBytes); err != nil {
		return "", err
	}
	return dstPath, nil
}

func writeManagedBytesExclusive(dstPath string, data []byte) error {
	f, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("创建托管截图文件失败: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(dstPath)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("写入托管截图失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("刷盘托管截图失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭托管截图失败: %w", err)
	}
	cleanup = false
	return nil
}

func writeManagedBytesToPath(dstPath string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return fmt.Errorf("准备托管截图恢复目录失败: %w", err)
	}
	tmpPath := dstPath + ".restore.tmp"
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("创建恢复截图临时文件失败: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("写入恢复截图失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("刷盘恢复截图失败: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("关闭恢复截图失败: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("落盘恢复截图失败: %w", err)
	}
	return nil
}

func (s *Service) ensureMediaRegistered(attID, targetPath string) string {
	if s == nil || s.mediaSrv == nil || attID == "" || targetPath == "" {
		return ""
	}
	cleaned := filepath.Clean(targetPath)
	s.mediaRegMu.RLock()
	if cur, ok := s.mediaRegs[attID]; ok && cur.target == cleaned && cur.url != "" {
		s.mediaRegMu.RUnlock()
		return cur.url
	}
	s.mediaRegMu.RUnlock()

	u := s.mediaSrv.RegisterFile(attID, cleaned)
	if u != "" {
		s.mediaRegMu.Lock()
		s.mediaRegs[attID] = mediaRegEntry{target: cleaned, url: u}
		s.mediaRegMu.Unlock()
	}
	return u
}

func (s *Service) unregisterMedia(attID string) {
	if s == nil || attID == "" {
		return
	}
	s.mediaRegMu.Lock()
	delete(s.mediaRegs, attID)
	s.mediaRegMu.Unlock()
	if s.mediaSrv != nil {
		s.mediaSrv.UnregisterFile(attID)
	}
}

func (s *Service) hydrateItem(src Item) Item {
	out := src
	atts := make([]Attachment, len(src.Attachments))
	copy(atts, src.Attachments)

	for i := range atts {
		a := &atts[i]
		// Enforce invariant on output as well: Managed cannot be true outside AttachmentsDir().
		if a.Managed && !s.isManagedAttachmentPath(a.Target) {
			a.Managed = false
		}
		switch a.Kind {
		case KindImage:
			fi, err := os.Stat(a.Target)
			a.Missing = (err != nil || fi.IsDir())
			if !a.Missing {
				a.PreviewURL = s.ensureMediaRegistered(a.ID, a.Target)
			} else {
				a.PreviewURL = ""
			}
		case KindFile:
			_, err := os.Stat(a.Target)
			a.Missing = (err != nil)
			a.PreviewURL = ""
		default:
			a.Missing = false
			a.PreviewURL = ""
		}
	}
	out.Attachments = atts
	return out
}

func (s *Service) queryItemDirect(id string) (Item, error) {
	var it Item
	err := s.st.QueryRow(
		`SELECT id, title, note, status, source_type, source_ref, created_at, completed_at
		 FROM todos WHERE id = ?`,
		id,
	).Scan(
		&it.ID, &it.Title, &it.Note, &it.Status,
		&it.SourceType, &it.SourceRef, &it.CreatedAt, &it.CompletedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, ErrTodoNotFound
	}
	if err != nil {
		return Item{}, err
	}

	rows, err := s.st.Query(
		`SELECT id, todo_id, kind, label, target, managed, created_at
		 FROM todo_attachments
		 WHERE todo_id = ?
		 ORDER BY created_at ASC, id ASC`,
		id,
	)
	if err != nil {
		return Item{}, err
	}
	defer rows.Close()

	it.Attachments = []Attachment{}
	for rows.Next() {
		var a Attachment
		var managedInt int
		if err := rows.Scan(&a.ID, &a.TodoID, &a.Kind, &a.Label, &a.Target, &managedInt, &a.CreatedAt); err != nil {
			return Item{}, err
		}
		a.Managed = (managedInt != 0) && s.isManagedAttachmentPath(a.Target)
		it.Attachments = append(it.Attachments, a)
	}
	if err := rows.Err(); err != nil {
		return Item{}, err
	}
	return it, nil
}

func (s *Service) buildSnapshot() (*todoSnapshot, error) {
	todoRows, err := s.st.Query(
		`SELECT id, title, note, status, source_type, source_ref, created_at, completed_at
		 FROM todos
		 ORDER BY CASE WHEN status = 'todo' THEN 0 ELSE 1 END ASC,
		          created_at DESC,
		          id DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer todoRows.Close()

	var rawItems []Item
	idxByID := make(map[string]int)
	todoCount := 0
	doneCount := 0

	for todoRows.Next() {
		var it Item
		if err := todoRows.Scan(
			&it.ID, &it.Title, &it.Note, &it.Status,
			&it.SourceType, &it.SourceRef, &it.CreatedAt, &it.CompletedAt,
		); err != nil {
			return nil, err
		}
		it.Attachments = []Attachment{}
		if it.Status == StatusDone {
			doneCount++
		} else {
			todoCount++
		}
		idxByID[it.ID] = len(rawItems)
		rawItems = append(rawItems, it)
	}
	if err := todoRows.Err(); err != nil {
		return nil, err
	}

	attRows, err := s.st.Query(
		`SELECT id, todo_id, kind, label, target, managed, created_at
		 FROM todo_attachments
		 ORDER BY created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer attRows.Close()

	for attRows.Next() {
		var a Attachment
		var managedInt int
		if err := attRows.Scan(&a.ID, &a.TodoID, &a.Kind, &a.Label, &a.Target, &managedInt, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Managed = (managedInt != 0) && s.isManagedAttachmentPath(a.Target)
		if idx, ok := idxByID[a.TodoID]; ok {
			rawItems[idx].Attachments = append(rawItems[idx].Attachments, a)
		}
	}
	if err := attRows.Err(); err != nil {
		return nil, err
	}

	cached := make([]cachedItem, len(rawItems))
	for i := range rawItems {
		it := &rawItems[i]
		var attMeta strings.Builder
		for j := range it.Attachments {
			if j > 0 {
				attMeta.WriteByte(' ')
			}
			attMeta.WriteString(it.Attachments[j].Label)
			if it.Attachments[j].Kind == KindURL {
				attMeta.WriteByte(' ')
				attMeta.WriteString(it.Attachments[j].Target)
			}
		}
		cached[i] = cachedItem{
			item:        *it,
			titleTokens: pinyin.Build(it.Title),
			noteTokens:  pinyin.Build(it.Note),
			attTokens:   pinyin.Build(attMeta.String()),
		}
	}

	return &todoSnapshot{
		items:     cached,
		idxByID:   idxByID,
		todoCount: todoCount,
		doneCount: doneCount,
	}, nil
}

func ensureTodoExistsInTx(tx *sql.Tx, todoID string) error {
	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM todos WHERE id = ?`, todoID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTodoNotFound
		}
		return err
	}
	return nil
}

func isSupportedImagePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return true
	default:
		return false
	}
}

func looksLikeDisallowedURI(s string) bool {
	trimmed := strings.TrimSpace(s)
	// Allow Windows drive letters such as "C:\..." or "C:/...".
	if len(trimmed) >= 3 && isASCIIAlpha(trimmed[0]) && trimmed[1] == ':' && (trimmed[2] == '\\' || trimmed[2] == '/') {
		return false
	}
	colon := strings.IndexByte(trimmed, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := trimmed[i]
		if i == 0 {
			if !isASCIIAlpha(c) {
				return false
			}
			continue
		}
		if !(isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func deriveURLLabel(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimSpace(rawURL)
}

func splitTextTitleAndBody(text string) (title string, extraBody string) {
	clean := strings.TrimSpace(strings.ToValidUTF8(text, ""))
	if clean == "" {
		return "未命名待办", ""
	}
	lines := strings.Split(clean, "\n")
	firstLine := ""
	firstIdx := 0
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		if t != "" {
			firstLine = t
			firstIdx = i
			break
		}
	}
	if firstLine == "" {
		return "未命名待办", ""
	}

	const maxTitleRunes = 100
	truncated := false
	if utf8.RuneCountInString(firstLine) > maxTitleRunes {
		runes := []rune(firstLine)
		title = strings.TrimSpace(string(runes[:maxTitleRunes])) + "…"
		truncated = true
	} else {
		title = firstLine
	}

	if truncated {
		return title, clean
	}
	if firstIdx+1 < len(lines) {
		rest := strings.TrimSpace(strings.Join(lines[firstIdx+1:], "\n"))
		return title, rest
	}
	return title, ""
}

func mergeNotes(a, b string) string {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	switch {
	case ta == "":
		return tb
	case tb == "":
		return ta
	default:
		return tb + "\n" + ta
	}
}

func deduplicateURLs(urls []string) []string {
	if len(urls) <= 1 {
		return urls
	}
	seen := make(map[string]struct{}, len(urls))
	out := make([]string, 0, len(urls))
	for _, u := range urls {
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

func newID(prefix string) string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return prefix + "_" + hex.EncodeToString(raw[:])
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

type weightedTokens struct {
	tok   pinyin.Tokens
	bonus int
}

func prepareMultiQueries(raw string) []pinyin.Query {
	fields := strings.Fields(raw)
	if len(fields) <= 1 {
		q := pinyin.PrepareQuery(raw)
		if q.Norm == "" {
			return nil
		}
		return []pinyin.Query{q}
	}
	out := make([]pinyin.Query, 0, len(fields))
	for _, f := range fields {
		q := pinyin.PrepareQuery(f)
		if q.Norm != "" {
			out = append(out, q)
		}
	}
	return out
}

func matchAllQueries(queries []pinyin.Query, fields ...weightedTokens) (int, bool) {
	if len(queries) == 0 {
		return 0, true
	}
	total := 0
	for _, q := range queries {
		best := 0
		matched := false
		for _, f := range fields {
			if s, ok := pinyin.MatchTokens(q, f.tok); ok {
				ws := s + f.bonus
				if ws > best {
					best = ws
				}
				matched = true
			}
		}
		if !matched {
			return 0, false
		}
		total += best
	}
	return total / len(queries), true
}
