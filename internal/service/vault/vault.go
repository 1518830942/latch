package vault

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/1518830942/mybox/internal/osopen"
	"github.com/1518830942/mybox/internal/pinyin"
	"github.com/1518830942/mybox/internal/snapcache"
	"github.com/1518830942/mybox/internal/store"
)

const defaultDocName = "未命名文档"

var (
	// ErrProjectNotFound indicates the target vault project ID does not exist.
	ErrProjectNotFound = errors.New("未找到对应的归档项目")
	// ErrDocNotFound indicates the target vault document ID does not exist.
	ErrDocNotFound = errors.New("未找到对应的归档文档")
	// ErrVersionNotFound indicates the target vault version ID does not exist.
	ErrVersionNotFound = errors.New("未找到对应的归档版本")
	// ErrTargetExists indicates the destination version file already exists on disk.
	ErrTargetExists = errors.New("目标版本文件已存在，拒绝覆盖已有归档")
	// ErrInvalidInput indicates invalid or unsafe parameters were supplied.
	ErrInvalidInput = errors.New("归档参数无效或包含非法字符")
)

// VaultProject represents a bound department/project directory on disk.
type VaultProject struct {
	ID         string `json:"id"`
	Department string `json:"department"`
	Project    string `json:"project"`
	DirPath    string `json:"dirPath"`
	DocCount   int    `json:"docCount"`
	CreatedAt  int64  `json:"createdAt"`
}

// VaultVersion represents a single physical versioned file stored directly in the project folder.
type VaultVersion struct {
	ID           string `json:"id"`
	DocID        string `json:"docId"`
	VersionLabel string `json:"versionLabel"`
	FilePath     string `json:"filePath"`
	Note         string `json:"note"`
	FileSize     int64  `json:"fileSize"`
	CreatedAt    int64  `json:"createdAt"`
	IsActive     bool   `json:"isActive"`
	Missing      bool   `json:"missing"`
}

// VaultDoc groups flat versioned files belonging to the same logical document inside a project.
type VaultDoc struct {
	ID                 string         `json:"id"`
	ProjectID          string         `json:"projectId"`
	Department         string         `json:"department"`
	Project            string         `json:"project"`
	DocName            string         `json:"docName"`
	Ext                string         `json:"ext"`
	ActiveVersionID    string         `json:"activeVersionId"`
	ActiveVersionLabel string         `json:"activeVersionLabel"`
	ActiveFilePath     string         `json:"activeFilePath"`
	ActiveMissing      bool           `json:"activeMissing"`
	UpdatedAt          int64          `json:"updatedAt"`
	Versions           []VaultVersion `json:"versions"`
}

// FileInRequest specifies parameters for archiving a file into a bound project directory.
type FileInRequest struct {
	ProjectID    string `json:"projectId"`
	SourcePath   string `json:"sourcePath"`
	DocName      string `json:"docName"`
	VersionLabel string `json:"versionLabel"`
	Note         string `json:"note"`
	Move         bool   `json:"move"`
}

type cachedProject struct {
	proj       VaultProject
	deptTokens pinyin.Tokens
	projTokens pinyin.Tokens
	fullTokens pinyin.Tokens
	dirTokens  pinyin.Tokens
}

type cachedDoc struct {
	doc        VaultDoc
	nameTokens pinyin.Tokens
	fileTokens pinyin.Tokens
	projTokens pinyin.Tokens
	deptTokens pinyin.Tokens
	metaTokens pinyin.Tokens
}

type vaultSnapshot struct {
	projects   []cachedProject
	projByID   map[string]int
	docs       []cachedDoc
	docsByProj map[string][]int
	verPathMap map[string]string
}

type diskCandidate struct {
	filePath     string
	docName      string
	versionLabel string
	ext          string
	fileSize     int64
	modTimeMilli int64
}

// Service manages department/project flat multi-version file archiving.
type Service struct {
	st         *store.Store
	mu         sync.Mutex
	mirror     *snapcache.Mirror[*vaultSnapshot]
	onOpenFunc atomic.Pointer[func()]
}

// New constructs a vault Service backed by st.
func New(st *store.Store) *Service {
	s := &Service{st: st}
	var genFn func() uint64
	if st != nil {
		genFn = st.CommitGen
	}
	s.mirror = snapcache.NewMirror(genFn, s.buildSnapshot)
	return s
}

// SetOnOpenAction registers an optional callback invoked after successfully opening or revealing a version.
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

// ParseVersionedFilename parses a flat filename (or path) into its logical docName,
// normalized versionLabel ("" when unversioned), and lowercase extension ("" for extensionless
// files such as "Makefile" and pure dotfiles such as ".env" or ".env_v1.0").
func ParseVersionedFilename(filename string) (docName, versionLabel, ext string) {
	base := extractCleanBase(filename)
	if base == "" || isAllDotsOrSpaces(base) {
		return defaultDocName, "", ""
	}

	stem := base
	if lastDot := strings.LastIndexByte(base, '.'); lastDot > 0 {
		prefix := base[:lastDot]
		suffix := base[lastDot:]
		if !isAllDotsOrSpaces(prefix) && isValidFileExt(suffix) {
			stem = prefix
			ext = strings.ToLower(suffix)
		}
	}

	if rawDoc, ver, ok := splitTrailingVersion(stem); ok {
		cleanedDoc := cleanDocToken(rawDoc)
		if cleanedDoc != "" && !isAllDotsOrSpaces(cleanedDoc) {
			return cleanedDoc, ver, ext
		}
	}

	cleanedStem := cleanDocToken(stem)
	if cleanedStem == "" || isAllDotsOrSpaces(cleanedStem) {
		return defaultDocName, "", ""
	}
	return cleanedStem, "", ext
}

// FormatVersionedFilename produces a flat versioned filename "<docName>_v<versionLabel><ext>".
// It strips duplicate leading 'v'/'V' prefixes from versionLabel, rejects path separators,
// ".." segments, and control characters, and guarantees idempotent round-tripping with ParseVersionedFilename.
func FormatVersionedFilename(docName, versionLabel, ext string) string {
	cleanDoc := cleanDocToken(docName)
	if cleanDoc == "" || isAllDotsOrSpaces(cleanDoc) {
		cleanDoc = defaultDocName
	}

	normVer, err := normalizeVersionLabelStrict(versionLabel)
	if err != nil || !isParseableVersionBody(normVer) {
		normVer = "1.0"
	}

	cleanExt := normalizeExtForFormat(ext)
	return cleanDoc + "_v" + normVer + cleanExt
}

func extractCleanBase(raw string) string {
	if raw == "" {
		return ""
	}
	s := strings.ToValidUTF8(raw, "")
	s = stripControlChars(s)
	s = strings.TrimRight(s, "/\\ \t")
	if idx := strings.LastIndexAny(s, "/\\"); idx >= 0 {
		s = s[idx+1:]
	}
	return strings.TrimSpace(s)
}

func cleanDocToken(raw string) string {
	if raw == "" {
		return ""
	}
	s := strings.ToValidUTF8(raw, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || r == '/' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if out == "" || isAllDotsOrSpaces(out) {
		return ""
	}
	return out
}

func stripControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func hasControlOrSep(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || r == '/' || r == '\\' {
			return true
		}
	}
	return false
}

func isAllDotsOrSpaces(s string) bool {
	for _, r := range s {
		if r != '.' && !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// isValidFileExt reports whether ext is a syntactic file extension beginning with '.',
// length 2..16, composed strictly of ASCII alphanumerics with at least one ASCII letter.
// Pure numeric dot segments such as ".0" or ".10" in "Makefile_v1.0" or ".env_v1.0"
// are never misclassified as file extensions.
func isValidFileExt(ext string) bool {
	if len(ext) < 2 || len(ext) > 16 || ext[0] != '.' {
		return false
	}
	hasLetter := false
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasLetter = true
		case c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return hasLetter
}

func normalizeExtForFormat(rawExt string) string {
	trimmed := strings.TrimSpace(strings.ToValidUTF8(rawExt, ""))
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, ".") {
		trimmed = "." + trimmed
	}
	if !isValidFileExt(trimmed) {
		return ""
	}
	return strings.ToLower(trimmed)
}

func splitTrailingVersion(stem string) (rawDoc, normVer string, ok bool) {
	// Search from the right for "_[vV]+<versionBody>" where <versionBody> starts with an ASCII digit.
	idx := strings.LastIndexByte(stem, '_')
	if idx <= 0 || idx+2 > len(stem) {
		return "", "", false
	}
	rawDoc = stem[:idx]
	if isAllDotsOrSpaces(rawDoc) {
		return "", "", false
	}

	after := stem[idx+1:]
	vCount := 0
	for vCount < len(after) && (after[vCount] == 'v' || after[vCount] == 'V') {
		vCount++
	}
	if vCount == 0 || vCount >= len(after) {
		return "", "", false
	}

	verBody := after[vCount:]
	if !isParseableVersionBody(verBody) {
		return "", "", false
	}
	return rawDoc, verBody, true
}

// isParseableVersionBody checks that ver starts with [0-9], contains only [0-9A-Za-z.+-],
// has no "..", does not end with '.', '-', or '+', and when it contains a dot its final
// dot-segment would not itself be peeled off as a standalone file extension.
func isParseableVersionBody(ver string) bool {
	if len(ver) == 0 || len(ver) > 64 {
		return false
	}
	if ver[0] < '0' || ver[0] > '9' {
		return false
	}
	last := ver[len(ver)-1]
	if last == '.' || last == '-' || last == '+' {
		return false
	}
	if strings.Contains(ver, "..") {
		return false
	}
	for i := 0; i < len(ver); i++ {
		c := ver[i]
		if !((c >= '0' && c <= '9') ||
			(c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			c == '.' || c == '-' || c == '+') {
			return false
		}
	}
	if lastDot := strings.LastIndexByte(ver, '.'); lastDot >= 0 {
		if isValidFileExt(ver[lastDot:]) {
			return false
		}
	}
	return true
}

func normalizeVersionLabelStrict(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: 版本号不能为空", ErrInvalidInput)
	}
	if !utf8.ValidString(raw) || hasControlOrSep(raw) {
		return "", fmt.Errorf("%w: 版本号包含非法字符", ErrInvalidInput)
	}
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("%w: 版本号禁止包含路径跳转符", ErrInvalidInput)
	}
	for len(trimmed) > 0 && (trimmed[0] == 'v' || trimmed[0] == 'V') {
		trimmed = trimmed[1:]
	}
	if trimmed == "" {
		return "", fmt.Errorf("%w: 版本号不能为空", ErrInvalidInput)
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if !((c >= '0' && c <= '9') ||
			(c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			c == '.' || c == '-' || c == '+') {
			return "", fmt.Errorf("%w: 版本号包含不支持的字符 %q", ErrInvalidInput, trimmed)
		}
	}
	last := trimmed[len(trimmed)-1]
	if trimmed[0] == '.' || trimmed[0] == '-' || trimmed[0] == '+' ||
		last == '.' || last == '-' || last == '+' ||
		strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("%w: 版本号格式无效 %q", ErrInvalidInput, raw)
	}
	return trimmed, nil
}

// compareVersionLabels compares two version labels semantically (e.g. "1.10" > "1.2" > "1.0",
// and "1.0" > "1.0-rc.2" > "1.0-rc.1").
func compareVersionLabels(a, b string) int {
	na := stripLeadingV(strings.TrimSpace(a))
	nb := stripLeadingV(strings.TrimSpace(b))
	if na == nb {
		return 0
	}

	mainA, preA := splitPreRelease(na)
	mainB, preB := splitPreRelease(nb)

	segsA := strings.Split(mainA, ".")
	segsB := strings.Split(mainB, ".")
	maxLen := max(len(segsA), len(segsB))
	for i := 0; i < maxLen; i++ {
		sa := "0"
		if i < len(segsA) && segsA[i] != "" {
			sa = segsA[i]
		}
		sb := "0"
		if i < len(segsB) && segsB[i] != "" {
			sb = segsB[i]
		}
		if cmp := compareVersionToken(sa, sb); cmp != 0 {
			return cmp
		}
	}

	// Normal release ranks higher than pre-release of the same main version.
	if preA == "" && preB != "" {
		return 1
	}
	if preA != "" && preB == "" {
		return -1
	}
	if preA != "" && preB != "" {
		pSegsA := strings.Split(preA, ".")
		pSegsB := strings.Split(preB, ".")
		pMin := min(len(pSegsA), len(pSegsB))
		for i := 0; i < pMin; i++ {
			if cmp := compareVersionToken(pSegsA[i], pSegsB[i]); cmp != 0 {
				return cmp
			}
		}
		if len(pSegsA) != len(pSegsB) {
			if len(pSegsA) > len(pSegsB) {
				return 1
			}
			return -1
		}
	}

	if len(segsA) != len(segsB) {
		if len(segsA) > len(segsB) {
			return 1
		}
		return -1
	}
	return strings.Compare(na, nb)
}

func stripLeadingV(s string) string {
	for len(s) > 0 && (s[0] == 'v' || s[0] == 'V') {
		s = s[1:]
	}
	return s
}

func splitPreRelease(ver string) (mainPart, prePart string) {
	// Strip build metadata (+...) for ordering comparison, then split on '-'.
	base := ver
	if plusIdx := strings.IndexByte(base, '+'); plusIdx >= 0 {
		base = base[:plusIdx]
	}
	if dashIdx := strings.IndexByte(base, '-'); dashIdx >= 0 {
		return base[:dashIdx], base[dashIdx+1:]
	}
	return base, ""
}

func compareVersionToken(a, b string) int {
	numA := isAllASCIIDigits(a)
	numB := isAllASCIIDigits(b)
	if numA && numB {
		ca := strings.TrimLeft(a, "0")
		cb := strings.TrimLeft(b, "0")
		if len(ca) != len(cb) {
			if len(ca) > len(cb) {
				return 1
			}
			return -1
		}
		return strings.Compare(ca, cb)
	}
	if numA != numB {
		if numA {
			return -1
		}
		return 1
	}
	return strings.Compare(strings.ToLower(a), strings.ToLower(b))
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// incrementVersionLabel increments the minor/patch trailing numeric component of ver
// (e.g. "1.0" -> "1.1", "2.3" -> "2.4", "1.2.9" -> "1.2.10").
func incrementVersionLabel(ver string) string {
	clean := stripLeadingV(strings.TrimSpace(ver))
	if clean == "" {
		return "1.0"
	}
	mainPart, _ := splitPreRelease(clean)
	if mainPart == "" {
		return "1.0"
	}
	parts := strings.Split(mainPart, ".")
	for i := len(parts) - 1; i >= 0; i-- {
		if isAllASCIIDigits(parts[i]) {
			parts[i] = incrementDecimalDigits(parts[i])
			if len(parts) == 1 {
				return parts[0] + ".0"
			}
			return strings.Join(parts, ".")
		}
	}
	return "1.0"
}

func incrementDecimalDigits(numStr string) string {
	trimmed := strings.TrimLeft(numStr, "0")
	if trimmed == "" {
		return "1"
	}
	if n, err := strconv.ParseUint(trimmed, 10, 64); err == nil && n < ^uint64(0) {
		return strconv.FormatUint(n+1, 10)
	}
	buf := []byte(trimmed)
	carry := byte(1)
	for i := len(buf) - 1; i >= 0 && carry > 0; i-- {
		sum := (buf[i] - '0') + carry
		buf[i] = '0' + (sum % 10)
		carry = sum / 10
	}
	if carry > 0 {
		return "1" + string(buf)
	}
	return string(buf)
}

func newID(prefix string) string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return prefix + "_" + hex.EncodeToString(raw[:])
}

// AddProject creates or binds a department/project directory idempotently and indexes any existing files inside it.
func (s *Service) AddProject(department, project, dirPath string) (VaultProject, error) {
	if s == nil || s.st == nil {
		return VaultProject{}, errors.New("归档存储未初始化")
	}
	dept := strings.TrimSpace(department)
	proj := strings.TrimSpace(project)
	rawDir := strings.TrimSpace(dirPath)
	if dept == "" || proj == "" || rawDir == "" {
		return VaultProject{}, fmt.Errorf("%w: 部门、项目名称与目录路径均不能为空", ErrInvalidInput)
	}
	if hasControlCharsOnly(dept) || hasControlCharsOnly(proj) || hasControlCharsOnly(rawDir) {
		return VaultProject{}, fmt.Errorf("%w: 参数包含非法控制字符", ErrInvalidInput)
	}

	absDir, err := filepath.Abs(filepath.Clean(rawDir))
	if err != nil {
		return VaultProject{}, fmt.Errorf("解析项目目录失败: %w", err)
	}

	info, statErr := os.Stat(absDir)
	if errors.Is(statErr, os.ErrNotExist) {
		if mkErr := os.MkdirAll(absDir, 0o755); mkErr != nil {
			return VaultProject{}, fmt.Errorf("创建项目目录失败: %w", mkErr)
		}
	} else if statErr != nil {
		return VaultProject{}, fmt.Errorf("访问项目目录失败: %w", statErr)
	} else if !info.IsDir() {
		return VaultProject{}, fmt.Errorf("%w: 目标路径不是文件夹", ErrInvalidInput)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	diskFiles, err := readProjectDiskFiles(absDir)
	if err != nil {
		return VaultProject{}, err
	}

	now := time.Now().UnixMilli()
	var out VaultProject
	err = s.st.WithTx(func(tx *sql.Tx) error {
		var existingID string
		var createdAt int64
		qErr := tx.QueryRow(
			`SELECT id, created_at FROM vault_projects WHERE dir_path = ?`,
			absDir,
		).Scan(&existingID, &createdAt)

		if errors.Is(qErr, sql.ErrNoRows) {
			existingID = newID("vp")
			createdAt = now
			if _, execErr := tx.Exec(
				`INSERT INTO vault_projects (id, department, project, dir_path, created_at)
				 VALUES (?, ?, ?, ?, ?)`,
				existingID, dept, proj, absDir, createdAt,
			); execErr != nil {
				return fmt.Errorf("写入归档项目失败: %w", execErr)
			}
		} else if qErr != nil {
			return fmt.Errorf("查询归档项目失败: %w", qErr)
		} else {
			if _, execErr := tx.Exec(
				`UPDATE vault_projects SET department = ?, project = ? WHERE id = ?`,
				dept, proj, existingID,
			); execErr != nil {
				return fmt.Errorf("更新归档项目信息失败: %w", execErr)
			}
		}

		if _, syncErr := syncProjectInTx(tx, existingID, diskFiles, now); syncErr != nil {
			return syncErr
		}

		var docCount int
		if cntErr := tx.QueryRow(
			`SELECT COUNT(*) FROM vault_docs WHERE project_id = ?`,
			existingID,
		).Scan(&docCount); cntErr != nil {
			return cntErr
		}

		out = VaultProject{
			ID:         existingID,
			Department: dept,
			Project:    proj,
			DirPath:    absDir,
			DocCount:   docCount,
			CreatedAt:  createdAt,
		}
		return nil
	})
	if err != nil {
		return VaultProject{}, err
	}
	return out, nil
}

// RemoveProject unbinds projectID from the SQLite index without ever deleting
// the user's real directory or files on disk.
func (s *Service) RemoveProject(projectID string) error {
	if s == nil || s.st == nil {
		return errors.New("归档存储未初始化")
	}
	id := strings.TrimSpace(projectID)
	if id == "" {
		return ErrProjectNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.st.ExecWrite(`DELETE FROM vault_projects WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("移除归档项目索引失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return ErrProjectNotFound
	}
	return nil
}

// ScanBaseDir scans a two-level "<baseDir>/<department>/<project>" directory tree,
// writes all discovered projects and flat versioned files in a single SQLite transaction,
// and selects the semantically highest version of each document as active_version_id.
func (s *Service) ScanBaseDir(baseDir string) (addedProjects int, syncedVersions int, err error) {
	if s == nil || s.st == nil {
		return 0, 0, errors.New("归档存储未初始化")
	}
	trimmed := strings.TrimSpace(baseDir)
	if trimmed == "" || hasControlCharsOnly(trimmed) {
		return 0, 0, fmt.Errorf("%w: 根目录路径无效", ErrInvalidInput)
	}

	absBase, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return 0, 0, fmt.Errorf("解析归档根目录失败: %w", err)
	}
	info, err := os.Stat(absBase)
	if err != nil {
		return 0, 0, fmt.Errorf("无法访问归档根目录: %w", err)
	}
	if !info.IsDir() {
		return 0, 0, fmt.Errorf("%w: 归档根路径不是文件夹", ErrInvalidInput)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	type scannedProj struct {
		department string
		project    string
		dirPath    string
		files      []diskCandidate
	}

	deptEntries, err := os.ReadDir(absBase)
	if err != nil {
		return 0, 0, fmt.Errorf("读取部门目录失败: %w", err)
	}

	var discovered []scannedProj
	for _, dEntry := range deptEntries {
		deptName := dEntry.Name()
		if strings.HasPrefix(deptName, ".") {
			continue
		}
		deptPath := filepath.Join(absBase, deptName)
		if !isDirEntryOrSymlinkDir(deptPath, dEntry) {
			continue
		}

		projEntries, pErr := os.ReadDir(deptPath)
		if pErr != nil {
			continue
		}
		for _, pEntry := range projEntries {
			projName := pEntry.Name()
			if strings.HasPrefix(projName, ".") {
				continue
			}
			projPath := filepath.Join(deptPath, projName)
			if !isDirEntryOrSymlinkDir(projPath, pEntry) {
				continue
			}
			absProjPath, absErr := filepath.Abs(filepath.Clean(projPath))
			if absErr != nil {
				continue
			}
			files, fErr := readProjectDiskFiles(absProjPath)
			if fErr != nil {
				continue
			}
			discovered = append(discovered, scannedProj{
				department: deptName,
				project:    projName,
				dirPath:    absProjPath,
				files:      files,
			})
		}
	}

	now := time.Now().UnixMilli()
	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		for _, item := range discovered {
			var projID string
			qErr := tx.QueryRow(
				`SELECT id FROM vault_projects WHERE dir_path = ?`,
				item.dirPath,
			).Scan(&projID)
			if errors.Is(qErr, sql.ErrNoRows) {
				projID = newID("vp")
				if _, execErr := tx.Exec(
					`INSERT INTO vault_projects (id, department, project, dir_path, created_at)
					 VALUES (?, ?, ?, ?, ?)`,
					projID, item.department, item.project, item.dirPath, now,
				); execErr != nil {
					return fmt.Errorf("批量注册项目 %s/%s 失败: %w", item.department, item.project, execErr)
				}
				addedProjects++
			} else if qErr != nil {
				return qErr
			}

			nSynced, syncErr := syncProjectInTx(tx, projID, item.files, now)
			if syncErr != nil {
				return syncErr
			}
			syncedVersions += nSynced
		}
		return nil
	})
	if txErr != nil {
		return 0, 0, txErr
	}
	return addedProjects, syncedVersions, nil
}

// SyncProject reconciles externally added, renamed, or deleted files inside projectID's folder,
// prunes ghost document groups with zero remaining versions, and returns the count of newly indexed versions.
func (s *Service) SyncProject(projectID string) (int, error) {
	if s == nil || s.st == nil {
		return 0, errors.New("归档存储未初始化")
	}
	id := strings.TrimSpace(projectID)
	if id == "" {
		return 0, ErrProjectNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var dirPath string
	if err := s.st.QueryRow(`SELECT dir_path FROM vault_projects WHERE id = ?`, id).Scan(&dirPath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrProjectNotFound
		}
		return 0, err
	}

	diskFiles, err := readProjectDiskFiles(dirPath)
	if err != nil {
		return 0, err
	}

	now := time.Now().UnixMilli()
	var synced int
	err = s.st.WithTx(func(tx *sql.Tx) error {
		var exists int
		if qErr := tx.QueryRow(`SELECT 1 FROM vault_projects WHERE id = ?`, id).Scan(&exists); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return ErrProjectNotFound
			}
			return qErr
		}
		n, sErr := syncProjectInTx(tx, id, diskFiles, now)
		if sErr != nil {
			return sErr
		}
		synced = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return synced, nil
}

func isDirEntryOrSymlinkDir(fullPath string, entry os.DirEntry) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&os.ModeSymlink != 0 {
		if fi, err := os.Stat(fullPath); err == nil && fi.IsDir() {
			return true
		}
	}
	return false
}

func isIgnoredOSMetadataFile(name string) bool {
	if name == "" || name == "." || name == ".." {
		return true
	}
	lower := strings.ToLower(name)
	if lower == ".ds_store" || lower == "thumbs.db" || lower == "desktop.ini" {
		return true
	}
	if strings.HasPrefix(name, "~$") || strings.HasPrefix(name, "._") {
		return true
	}
	return false
}

func readProjectDiskFiles(dirPath string) ([]diskCandidate, error) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil, fmt.Errorf("读取项目目录失败: %w", err)
	}

	out := make([]diskCandidate, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if isIgnoredOSMetadataFile(name) {
			continue
		}
		fullPath := filepath.Join(dirPath, name)
		fi, statErr := os.Stat(fullPath)
		if statErr != nil || fi.IsDir() {
			continue
		}
		docName, verLabel, ext := ParseVersionedFilename(name)
		if verLabel == "" {
			verLabel = "1.0"
		}
		modMilli := fi.ModTime().UnixMilli()
		if modMilli <= 0 {
			modMilli = time.Now().UnixMilli()
		}
		out = append(out, diskCandidate{
			filePath:     filepath.Clean(fullPath),
			docName:      docName,
			versionLabel: verLabel,
			ext:          ext,
			fileSize:     fi.Size(),
			modTimeMilli: modMilli,
		})
	}
	return out, nil
}

func syncProjectInTx(tx *sql.Tx, projectID string, diskFiles []diskCandidate, now int64) (int, error) {
	diskByPath := make(map[string]diskCandidate, len(diskFiles))
	for _, df := range diskFiles {
		diskByPath[df.filePath] = df
	}

	type existingVer struct {
		id           string
		docID        string
		versionLabel string
		filePath     string
		fileSize     int64
	}
	type existingDoc struct {
		id              string
		docName         string
		ext             string
		activeVersionID string
	}

	docRows, err := tx.Query(
		`SELECT id, doc_name, ext, active_version_id FROM vault_docs WHERE project_id = ?`,
		projectID,
	)
	if err != nil {
		return 0, err
	}
	docsByID := make(map[string]*existingDoc)
	type docKey struct {
		name string
		ext  string
	}
	docsByKey := make(map[docKey]*existingDoc)
	for docRows.Next() {
		d := &existingDoc{}
		if err := docRows.Scan(&d.id, &d.docName, &d.ext, &d.activeVersionID); err != nil {
			_ = docRows.Close()
			return 0, err
		}
		docsByID[d.id] = d
		docsByKey[docKey{name: d.docName, ext: d.ext}] = d
	}
	if err := docRows.Err(); err != nil {
		_ = docRows.Close()
		return 0, err
	}
	_ = docRows.Close()

	verRows, err := tx.Query(
		`SELECT vv.id, vv.doc_id, vv.version_label, vv.file_path, vv.file_size
		 FROM vault_versions vv
		 INNER JOIN vault_docs vd ON vd.id = vv.doc_id
		 WHERE vd.project_id = ?`,
		projectID,
	)
	if err != nil {
		return 0, err
	}
	var existingVers []existingVer
	for verRows.Next() {
		var ev existingVer
		if err := verRows.Scan(&ev.id, &ev.docID, &ev.versionLabel, &ev.filePath, &ev.fileSize); err != nil {
			_ = verRows.Close()
			return 0, err
		}
		existingVers = append(existingVers, ev)
	}
	if err := verRows.Err(); err != nil {
		_ = verRows.Close()
		return 0, err
	}
	_ = verRows.Close()

	knownPaths := make(map[string]struct{}, len(existingVers))
	type verRef struct {
		id    string
		label string
	}
	survivingByDoc := make(map[string][]verRef, len(docsByID))
	docsWithNewVer := make(map[string]bool)

	for _, ev := range existingVers {
		cleanP := filepath.Clean(ev.filePath)
		df, onDisk := diskByPath[cleanP]
		if !onDisk {
			if _, delErr := tx.Exec(`DELETE FROM vault_versions WHERE id = ?`, ev.id); delErr != nil {
				return 0, delErr
			}
			continue
		}
		knownPaths[cleanP] = struct{}{}
		if df.fileSize != ev.fileSize {
			if _, upErr := tx.Exec(
				`UPDATE vault_versions SET file_size = ? WHERE id = ?`,
				df.fileSize, ev.id,
			); upErr != nil {
				return 0, upErr
			}
		}
		survivingByDoc[ev.docID] = append(survivingByDoc[ev.docID], verRef{
			id:    ev.id,
			label: ev.versionLabel,
		})
	}

	addedVersions := 0
	for _, df := range diskFiles {
		if _, already := knownPaths[df.filePath]; already {
			continue
		}
		key := docKey{name: df.docName, ext: df.ext}
		doc, ok := docsByKey[key]
		if !ok {
			docID := newID("vd")
			if _, insErr := tx.Exec(
				`INSERT INTO vault_docs (id, project_id, doc_name, ext, active_version_id, updated_at)
				 VALUES (?, ?, ?, ?, '', ?)`,
				docID, projectID, df.docName, df.ext, now,
			); insErr != nil {
				return 0, insErr
			}
			doc = &existingDoc{
				id:      docID,
				docName: df.docName,
				ext:     df.ext,
			}
			docsByID[docID] = doc
			docsByKey[key] = doc
		}

		verID := newID("vv")
		createdAt := df.modTimeMilli
		if createdAt <= 0 {
			createdAt = now
		}
		if _, insErr := tx.Exec(
			`INSERT INTO vault_versions (id, doc_id, version_label, file_path, note, file_size, created_at)
			 VALUES (?, ?, ?, ?, '', ?, ?)`,
			verID, doc.id, df.versionLabel, df.filePath, df.fileSize, createdAt,
		); insErr != nil {
			return 0, insErr
		}

		survivingByDoc[doc.id] = append(survivingByDoc[doc.id], verRef{
			id:    verID,
			label: df.versionLabel,
		})
		docsWithNewVer[doc.id] = true
		addedVersions++
	}

	// Prune ghost document groups with zero remaining versions and ensure active_version_id
	// points to the semantically highest version when newly discovered or invalidated.
	for docID, doc := range docsByID {
		vers := survivingByDoc[docID]
		if len(vers) == 0 {
			if _, delErr := tx.Exec(`DELETE FROM vault_docs WHERE id = ?`, docID); delErr != nil {
				return 0, delErr
			}
			continue
		}

		activeValid := false
		for _, v := range vers {
			if v.id == doc.activeVersionID {
				activeValid = true
				break
			}
		}

		if !activeValid || docsWithNewVer[docID] {
			best := vers[0]
			for _, candidate := range vers[1:] {
				if compareVersionLabels(candidate.label, best.label) > 0 {
					best = candidate
				}
			}
			if best.id != doc.activeVersionID {
				if _, upErr := tx.Exec(
					`UPDATE vault_docs SET active_version_id = ?, updated_at = ? WHERE id = ?`,
					best.id, now, docID,
				); upErr != nil {
					return 0, upErr
				}
			}
		}
	}

	return addedVersions, nil
}

// SuggestVersion suggests the next non-conflicting semantic version label for a document
// inside projectID (returning "1.0" if no version exists yet, or incrementing the highest version
// such as "1.0" -> "1.1", "2.3" -> "2.4", and continuing past any existing files on disk).
func (s *Service) SuggestVersion(projectID, sourcePathOrDocName string) string {
	if s == nil || s.st == nil {
		return "1.0"
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	docName, _, ext := ParseVersionedFilename(sourcePathOrDocName)
	return s.suggestVersionLocked(strings.TrimSpace(projectID), docName, ext)
}

func (s *Service) suggestVersionLocked(projectID, docName, ext string) string {
	if projectID == "" || s.st == nil {
		return "1.0"
	}

	var dirPath string
	_ = s.st.QueryRow(`SELECT dir_path FROM vault_projects WHERE id = ?`, projectID).Scan(&dirPath)

	effectiveExt := ext
	var docID string
	err := s.st.QueryRow(
		`SELECT id FROM vault_docs WHERE project_id = ? AND doc_name = ? AND ext = ?`,
		projectID, docName, effectiveExt,
	).Scan(&docID)
	if errors.Is(err, sql.ErrNoRows) && effectiveExt == "" {
		// Fallback when caller passed a bare logical document name without extension.
		_ = s.st.QueryRow(
			`SELECT id, ext FROM vault_docs WHERE project_id = ? AND doc_name = ? ORDER BY updated_at DESC LIMIT 1`,
			projectID, docName,
		).Scan(&docID, &effectiveExt)
	}

	existingLabels := make(map[string]struct{})
	highest := ""
	if docID != "" {
		rows, qErr := s.st.Query(`SELECT version_label FROM vault_versions WHERE doc_id = ?`, docID)
		if qErr == nil {
			for rows.Next() {
				var lbl string
				if rows.Scan(&lbl) == nil {
					norm := stripLeadingV(strings.TrimSpace(lbl))
					if norm != "" {
						existingLabels[norm] = struct{}{}
						if highest == "" || compareVersionLabels(norm, highest) > 0 {
							highest = norm
						}
					}
				}
			}
			_ = rows.Close()
		}
	}

	candidate := "1.0"
	if highest != "" {
		candidate = incrementVersionLabel(highest)
	}

	for guard := 0; guard < 10000; guard++ {
		if _, inDB := existingLabels[candidate]; !inDB {
			if dirPath == "" {
				return candidate
			}
			dstName := FormatVersionedFilename(docName, candidate, effectiveExt)
			dstPath := filepath.Join(dirPath, dstName)
			if _, statErr := os.Lstat(dstPath); errors.Is(statErr, os.ErrNotExist) {
				return candidate
			}
		}
		candidate = incrementVersionLabel(candidate)
	}
	return candidate
}

// FileIn archives req.SourcePath into req.ProjectID's bound directory with zero-overwrite guarantees:
//   - Serializes conflict detection, exclusive file creation, DB commit, and optional source cleanup under s.mu.Lock();
//   - Detects in-place archiving via os.SameFile so a file is never deleted onto itself;
//   - Exclusively creates dstPath with O_WRONLY|O_CREATE|O_EXCL + Sync() (never os.Rename overwriting an existing target);
//   - Automatically removes the newly created dstPath if the SQLite transaction fails, leaving SourcePath untouched;
//   - Removes SourcePath in Move mode ONLY after both disk Sync() and SQLite Commit() succeed.
func (s *Service) FileIn(req FileInRequest) (VaultDoc, error) {
	if s == nil || s.st == nil {
		return VaultDoc{}, errors.New("归档存储未初始化")
	}

	projID := strings.TrimSpace(req.ProjectID)
	rawSrc := strings.TrimSpace(req.SourcePath)
	if projID == "" || rawSrc == "" || hasControlCharsOnly(rawSrc) {
		return VaultDoc{}, fmt.Errorf("%w: 项目标识与源文件路径均不能为空", ErrInvalidInput)
	}

	absSrc, err := filepath.Abs(filepath.Clean(rawSrc))
	if err != nil {
		return VaultDoc{}, fmt.Errorf("解析源文件路径失败: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	srcInfo, err := os.Stat(absSrc)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return VaultDoc{}, fmt.Errorf("待归档的源文件不存在: %w", err)
		}
		return VaultDoc{}, fmt.Errorf("无法读取待归档的源文件: %w", err)
	}
	if srcInfo.IsDir() {
		return VaultDoc{}, fmt.Errorf("%w: 暂不支持将文件夹作为单文件归档", ErrInvalidInput)
	}

	var department, project, dirPath string
	if err := s.st.QueryRow(
		`SELECT department, project, dir_path FROM vault_projects WHERE id = ?`,
		projID,
	).Scan(&department, &project, &dirPath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return VaultDoc{}, ErrProjectNotFound
		}
		return VaultDoc{}, fmt.Errorf("查询目标项目失败: %w", err)
	}

	parsedDocName, _, parsedExt := ParseVersionedFilename(filepath.Base(absSrc))
	docName := parsedDocName
	ext := parsedExt

	if customDoc := strings.TrimSpace(req.DocName); customDoc != "" {
		if !utf8.ValidString(customDoc) || hasControlOrSep(customDoc) ||
			customDoc == "." || customDoc == ".." || strings.Contains(customDoc, "..") ||
			isAllDotsOrSpaces(customDoc) {
			return VaultDoc{}, fmt.Errorf("%w: 文档名称包含非法字符", ErrInvalidInput)
		}
		if ext != "" && len(customDoc) > len(ext) && strings.EqualFold(customDoc[len(customDoc)-len(ext):], ext) {
			trimmedStem := strings.TrimSpace(customDoc[:len(customDoc)-len(ext)])
			if trimmedStem != "" && !isAllDotsOrSpaces(trimmedStem) {
				customDoc = trimmedStem
			}
		}
		docName = customDoc
	}

	var versionLabel string
	if customVer := strings.TrimSpace(req.VersionLabel); customVer != "" {
		normVer, vErr := normalizeVersionLabelStrict(customVer)
		if vErr != nil {
			return VaultDoc{}, vErr
		}
		versionLabel = normVer
	} else {
		versionLabel = s.suggestVersionLocked(projID, docName, ext)
	}

	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		return VaultDoc{}, fmt.Errorf("准备归档项目目录失败: %w", err)
	}

	dstFileName := FormatVersionedFilename(docName, versionLabel, ext)
	// Re-verify exact formatted filename when custom non-digit version labels are used.
	if customVer := strings.TrimSpace(req.VersionLabel); customVer != "" {
		dstFileName = docName + "_v" + versionLabel + ext
	}
	dstPath := filepath.Clean(filepath.Join(dirPath, dstFileName))
	if filepath.Dir(dstPath) != filepath.Clean(dirPath) {
		return VaultDoc{}, fmt.Errorf("%w: 目标归档路径越界", ErrInvalidInput)
	}

	samePhysicalFile := false
	if dstInfo, statErr := os.Stat(dstPath); statErr == nil {
		if os.SameFile(srcInfo, dstInfo) {
			samePhysicalFile = true
		} else {
			return VaultDoc{}, fmt.Errorf("%w: %s", ErrTargetExists, dstFileName)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return VaultDoc{}, fmt.Errorf("检查目标归档路径失败: %w", statErr)
	}

	var writtenBytes int64
	createdNewFile := false
	if samePhysicalFile {
		writtenBytes = srcInfo.Size()
	} else {
		n, copyErr := copyFileExclusiveWithSync(absSrc, dstPath, srcInfo.Mode())
		if copyErr != nil {
			if errors.Is(copyErr, os.ErrExist) {
				return VaultDoc{}, fmt.Errorf("%w: %s", ErrTargetExists, dstFileName)
			}
			return VaultDoc{}, copyErr
		}
		writtenBytes = n
		createdNewFile = true
	}

	now := time.Now().UnixMilli()
	note := strings.TrimSpace(req.Note)
	var resultDocID string

	txErr := s.st.WithTx(func(tx *sql.Tx) error {
		var docID string
		qErr := tx.QueryRow(
			`SELECT id FROM vault_docs WHERE project_id = ? AND doc_name = ? AND ext = ?`,
			projID, docName, ext,
		).Scan(&docID)
		if errors.Is(qErr, sql.ErrNoRows) {
			docID = newID("vd")
			if _, insErr := tx.Exec(
				`INSERT INTO vault_docs (id, project_id, doc_name, ext, active_version_id, updated_at)
				 VALUES (?, ?, ?, ?, '', ?)`,
				docID, projID, docName, ext, now,
			); insErr != nil {
				return insErr
			}
		} else if qErr != nil {
			return qErr
		}

		var verID string
		vErr := tx.QueryRow(
			`SELECT id FROM vault_versions WHERE file_path = ?`,
			dstPath,
		).Scan(&verID)
		if errors.Is(vErr, sql.ErrNoRows) {
			verID = newID("vv")
			if _, insErr := tx.Exec(
				`INSERT INTO vault_versions (id, doc_id, version_label, file_path, note, file_size, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				verID, docID, versionLabel, dstPath, note, writtenBytes, now,
			); insErr != nil {
				return insErr
			}
		} else if vErr != nil {
			return vErr
		} else {
			if _, upErr := tx.Exec(
				`UPDATE vault_versions
				 SET doc_id = ?, version_label = ?, note = ?, file_size = ?
				 WHERE id = ?`,
				docID, versionLabel, note, writtenBytes, verID,
			); upErr != nil {
				return upErr
			}
		}

		if _, upErr := tx.Exec(
			`UPDATE vault_docs SET active_version_id = ?, updated_at = ? WHERE id = ?`,
			verID, now, docID,
		); upErr != nil {
			return upErr
		}

		resultDocID = docID
		return nil
	})
	if txErr != nil {
		if createdNewFile {
			_ = os.Remove(dstPath)
		}
		return VaultDoc{}, fmt.Errorf("归档入库失败，已回滚目标副本: %w", txErr)
	}

	if req.Move && !samePhysicalFile {
		if rmErr := os.Remove(absSrc); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return VaultDoc{}, fmt.Errorf("归档已完成，但移除源文件失败: %w", rmErr)
		}
	}

	return s.loadDocByID(resultDocID)
}

func copyFileExclusiveWithSync(srcPath, dstPath string, srcMode os.FileMode) (int64, error) {
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return 0, fmt.Errorf("打开源文件失败: %w", err)
	}
	defer srcFile.Close()

	// Ensure owner read/write bits so rollback cleanup works reliably on Windows/POSIX even for read-only sources.
	perm := (srcMode.Perm() & 0o777) | 0o600
	if perm == 0o600 {
		perm = 0o644
	}

	dstFile, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return 0, err
	}

	cleanupOnFail := true
	defer func() {
		if cleanupOnFail {
			_ = dstFile.Close()
			_ = os.Remove(dstPath)
		}
	}()

	written, err := io.Copy(dstFile, srcFile)
	if err != nil {
		return 0, fmt.Errorf("写入归档文件失败: %w", err)
	}
	if err := dstFile.Sync(); err != nil {
		return 0, fmt.Errorf("刷盘归档文件失败: %w", err)
	}
	if err := dstFile.Close(); err != nil {
		return 0, fmt.Errorf("关闭归档文件失败: %w", err)
	}
	cleanupOnFail = false
	return written, nil
}

// SwitchActiveVersion switches docID's active version to versionID.
func (s *Service) SwitchActiveVersion(docID, versionID string) error {
	if s == nil || s.st == nil {
		return errors.New("归档存储未初始化")
	}
	dID := strings.TrimSpace(docID)
	vID := strings.TrimSpace(versionID)
	if dID == "" {
		return ErrDocNotFound
	}
	if vID == "" {
		return ErrVersionNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.st.WithTx(func(tx *sql.Tx) error {
		var ownerDocID string
		if err := tx.QueryRow(`SELECT doc_id FROM vault_versions WHERE id = ?`, vID).Scan(&ownerDocID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrVersionNotFound
			}
			return err
		}
		if ownerDocID != dID {
			return fmt.Errorf("%w: 目标版本不属于该文档", ErrInvalidInput)
		}

		res, err := tx.Exec(
			`UPDATE vault_docs SET active_version_id = ?, updated_at = ? WHERE id = ?`,
			vID, time.Now().UnixMilli(), dID,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err == nil && affected == 0 {
			return ErrDocNotFound
		}
		return nil
	})
}

// ListProjects lists bound projects filtered by an optional Chinese/pinyin/substring query.
func (s *Service) ListProjects(query string) ([]VaultProject, error) {
	if s == nil || s.st == nil {
		return []VaultProject{}, nil
	}
	snap, _, err := s.mirror.Load()
	if err != nil {
		return nil, err
	}

	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		out := make([]VaultProject, len(snap.projects))
		for i := range snap.projects {
			out[i] = snap.projects[i].proj
		}
		return out, nil
	}

	qParts := prepareMultiQueries(trimmed)
	type scoredProj struct {
		proj  VaultProject
		score int
		idx   int
	}
	matched := make([]scoredProj, 0, len(snap.projects))
	for i := range snap.projects {
		cp := &snap.projects[i]
		score, ok := matchAllQueries(qParts,
			weightedTokens{tok: cp.projTokens, bonus: 30},
			weightedTokens{tok: cp.deptTokens, bonus: 15},
			weightedTokens{tok: cp.fullTokens, bonus: 10},
			weightedTokens{tok: cp.dirTokens, bonus: 0},
		)
		if ok {
			matched = append(matched, scoredProj{
				proj:  cp.proj,
				score: score,
				idx:   i,
			})
		}
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].score != matched[j].score {
			return matched[i].score > matched[j].score
		}
		return matched[i].idx < matched[j].idx
	})

	out := make([]VaultProject, len(matched))
	for i := range matched {
		out[i] = matched[i].proj
	}
	return out, nil
}

// ListDocs lists logical documents (optionally scoped to projectID) filtered by query,
// performing real-time disk checks to populate Missing and ActiveMissing flags.
func (s *Service) ListDocs(projectID, query string) ([]VaultDoc, error) {
	if s == nil || s.st == nil {
		return []VaultDoc{}, nil
	}
	snap, _, err := s.mirror.Load()
	if err != nil {
		return nil, err
	}

	projFilter := strings.TrimSpace(projectID)
	var candidateIndices []int
	if projFilter != "" {
		candidateIndices = snap.docsByProj[projFilter]
	} else {
		candidateIndices = make([]int, len(snap.docs))
		for i := range snap.docs {
			candidateIndices[i] = i
		}
	}

	if len(candidateIndices) == 0 {
		return []VaultDoc{}, nil
	}

	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		out := make([]VaultDoc, len(candidateIndices))
		for i, idx := range candidateIndices {
			out[i] = hydrateDocDiskStatus(snap.docs[idx].doc)
		}
		return out, nil
	}

	qParts := prepareMultiQueries(trimmed)
	type scoredDoc struct {
		docIdx int
		score  int
	}
	matched := make([]scoredDoc, 0, len(candidateIndices))
	for _, idx := range candidateIndices {
		cd := &snap.docs[idx]
		score, ok := matchAllQueries(qParts,
			weightedTokens{tok: cd.nameTokens, bonus: 40},
			weightedTokens{tok: cd.fileTokens, bonus: 25},
			weightedTokens{tok: cd.projTokens, bonus: 15},
			weightedTokens{tok: cd.deptTokens, bonus: 10},
			weightedTokens{tok: cd.metaTokens, bonus: 0},
		)
		if ok {
			matched = append(matched, scoredDoc{
				docIdx: idx,
				score:  score,
			})
		}
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].score != matched[j].score {
			return matched[i].score > matched[j].score
		}
		di := &snap.docs[matched[i].docIdx].doc
		dj := &snap.docs[matched[j].docIdx].doc
		if di.UpdatedAt != dj.UpdatedAt {
			return di.UpdatedAt > dj.UpdatedAt
		}
		return matched[i].docIdx < matched[j].docIdx
	})

	out := make([]VaultDoc, len(matched))
	for i, m := range matched {
		out[i] = hydrateDocDiskStatus(snap.docs[m.docIdx].doc)
	}
	return out, nil
}

// OpenVersion opens versionID's underlying file via the OS default application.
func (s *Service) OpenVersion(versionID string) error {
	filePath, err := s.resolveVersionPath(versionID)
	if err != nil {
		return err
	}
	if err := osopen.OpenPath(filePath); err != nil {
		return err
	}
	s.fireOnOpen()
	return nil
}

// RevealVersion highlights versionID's underlying file in Finder / Explorer / file manager.
func (s *Service) RevealVersion(versionID string) error {
	filePath, err := s.resolveVersionPath(versionID)
	if err != nil {
		return err
	}
	if err := osopen.RevealPath(filePath); err != nil {
		return err
	}
	s.fireOnOpen()
	return nil
}

func (s *Service) resolveVersionPath(versionID string) (string, error) {
	if s == nil || s.st == nil {
		return "", errors.New("归档存储未初始化")
	}
	id := strings.TrimSpace(versionID)
	if id == "" {
		return "", ErrVersionNotFound
	}
	if snap, _, err := s.mirror.Load(); err == nil {
		if p, ok := snap.verPathMap[id]; ok && p != "" {
			return p, nil
		}
	}
	var filePath string
	if err := s.st.QueryRow(`SELECT file_path FROM vault_versions WHERE id = ?`, id).Scan(&filePath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrVersionNotFound
		}
		return "", err
	}
	return filePath, nil
}

func (s *Service) loadDocByID(docID string) (VaultDoc, error) {
	snap, _, err := s.mirror.Load()
	if err != nil {
		return VaultDoc{}, err
	}
	for i := range snap.docs {
		if snap.docs[i].doc.ID == docID {
			return hydrateDocDiskStatus(snap.docs[i].doc), nil
		}
	}
	return VaultDoc{}, ErrDocNotFound
}

func hydrateDocDiskStatus(src VaultDoc) VaultDoc {
	out := src
	vers := make([]VaultVersion, len(src.Versions))
	copy(vers, src.Versions)

	activeFound := false
	for i := range vers {
		v := &vers[i]
		v.IsActive = (v.ID == out.ActiveVersionID)
		fi, err := os.Stat(v.FilePath)
		v.Missing = (err != nil || fi.IsDir())
		if v.IsActive {
			activeFound = true
			out.ActiveVersionLabel = v.VersionLabel
			out.ActiveFilePath = v.FilePath
			out.ActiveMissing = v.Missing
		}
	}
	if !activeFound && len(vers) > 0 {
		out.ActiveVersionLabel = vers[0].VersionLabel
		out.ActiveFilePath = vers[0].FilePath
		out.ActiveMissing = vers[0].Missing
	}
	out.Versions = vers
	return out
}

func (s *Service) buildSnapshot() (*vaultSnapshot, error) {
	projRows, err := s.st.Query(
		`SELECT id, department, project, dir_path, created_at
		 FROM vault_projects
		 ORDER BY department ASC, project ASC, created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer projRows.Close()

	var rawProjs []VaultProject
	projByID := make(map[string]int)
	for projRows.Next() {
		var vp VaultProject
		if err := projRows.Scan(&vp.ID, &vp.Department, &vp.Project, &vp.DirPath, &vp.CreatedAt); err != nil {
			return nil, err
		}
		projByID[vp.ID] = len(rawProjs)
		rawProjs = append(rawProjs, vp)
	}
	if err := projRows.Err(); err != nil {
		return nil, err
	}

	docRows, err := s.st.Query(
		`SELECT id, project_id, doc_name, ext, active_version_id, updated_at
		 FROM vault_docs
		 ORDER BY updated_at DESC, doc_name ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer docRows.Close()

	var rawDocs []VaultDoc
	docIdxByID := make(map[string]int)
	for docRows.Next() {
		var vd VaultDoc
		if err := docRows.Scan(&vd.ID, &vd.ProjectID, &vd.DocName, &vd.Ext, &vd.ActiveVersionID, &vd.UpdatedAt); err != nil {
			return nil, err
		}
		if pIdx, ok := projByID[vd.ProjectID]; ok {
			vd.Department = rawProjs[pIdx].Department
			vd.Project = rawProjs[pIdx].Project
			rawProjs[pIdx].DocCount++
		}
		vd.Versions = []VaultVersion{}
		docIdxByID[vd.ID] = len(rawDocs)
		rawDocs = append(rawDocs, vd)
	}
	if err := docRows.Err(); err != nil {
		return nil, err
	}

	verRows, err := s.st.Query(
		`SELECT id, doc_id, version_label, file_path, note, file_size, created_at
		 FROM vault_versions
		 ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer verRows.Close()

	verPathMap := make(map[string]string)
	for verRows.Next() {
		var vv VaultVersion
		if err := verRows.Scan(&vv.ID, &vv.DocID, &vv.VersionLabel, &vv.FilePath, &vv.Note, &vv.FileSize, &vv.CreatedAt); err != nil {
			return nil, err
		}
		verPathMap[vv.ID] = vv.FilePath
		if dIdx, ok := docIdxByID[vv.DocID]; ok {
			vv.IsActive = (vv.ID == rawDocs[dIdx].ActiveVersionID)
			rawDocs[dIdx].Versions = append(rawDocs[dIdx].Versions, vv)
		}
	}
	if err := verRows.Err(); err != nil {
		return nil, err
	}

	cachedProjs := make([]cachedProject, len(rawProjs))
	for i := range rawProjs {
		vp := rawProjs[i]
		cachedProjs[i] = cachedProject{
			proj:       vp,
			deptTokens: pinyin.Build(vp.Department),
			projTokens: pinyin.Build(vp.Project),
			fullTokens: pinyin.Build(vp.Department + " " + vp.Project),
			dirTokens:  pinyin.Build(filepath.Base(vp.DirPath)),
		}
	}

	cachedDocs := make([]cachedDoc, len(rawDocs))
	docsByProj := make(map[string][]int, len(rawProjs))
	for i := range rawDocs {
		vd := &rawDocs[i]
		slices.SortFunc(vd.Versions, func(a, b VaultVersion) int {
			if cmp := compareVersionLabels(b.VersionLabel, a.VersionLabel); cmp != 0 {
				return cmp
			}
			if a.CreatedAt != b.CreatedAt {
				if b.CreatedAt > a.CreatedAt {
					return 1
				}
				return -1
			}
			return strings.Compare(a.ID, b.ID)
		})

		var metaBuilder strings.Builder
		metaBuilder.WriteString(vd.Department)
		metaBuilder.WriteByte(' ')
		metaBuilder.WriteString(vd.Project)
		metaBuilder.WriteByte(' ')
		metaBuilder.WriteString(vd.DocName)
		metaBuilder.WriteString(vd.Ext)
		for j := range vd.Versions {
			v := &vd.Versions[j]
			if v.IsActive {
				vd.ActiveVersionLabel = v.VersionLabel
				vd.ActiveFilePath = v.FilePath
			}
			metaBuilder.WriteByte(' ')
			metaBuilder.WriteString("v")
			metaBuilder.WriteString(v.VersionLabel)
			if v.Note != "" {
				metaBuilder.WriteByte(' ')
				metaBuilder.WriteString(v.Note)
			}
		}
		if vd.ActiveFilePath == "" && len(vd.Versions) > 0 {
			vd.ActiveVersionLabel = vd.Versions[0].VersionLabel
			vd.ActiveFilePath = vd.Versions[0].FilePath
		}

		cachedDocs[i] = cachedDoc{
			doc:        *vd,
			nameTokens: pinyin.Build(vd.DocName),
			fileTokens: pinyin.Build(vd.DocName + vd.Ext),
			projTokens: pinyin.Build(vd.Project),
			deptTokens: pinyin.Build(vd.Department),
			metaTokens: pinyin.Build(metaBuilder.String()),
		}
		docsByProj[vd.ProjectID] = append(docsByProj[vd.ProjectID], i)
	}

	return &vaultSnapshot{
		projects:   cachedProjs,
		projByID:   projByID,
		docs:       cachedDocs,
		docsByProj: docsByProj,
		verPathMap: verPathMap,
	}, nil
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

func hasControlCharsOnly(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
