package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const (
	DBFileName       = "latch.db"
	LegacyDBFileName = "mybox.db"

	currentSchemaVersion = 1
	initialSteadyGen     = uint64(2)

	writeURIQuery = "_txlock=immediate&_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL&_synchronous=NORMAL"
	readURIQuery  = "_query_only=on&_busy_timeout=5000&_foreign_keys=on&_pragma=temp_store%3DMEMORY"
)

var schemaV1Statements = []string{
	`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	);`,
	`CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at INTEGER NOT NULL
	);`,
	`CREATE TABLE IF NOT EXISTS app_usage (
		app_path TEXT PRIMARY KEY,
		launch_count INTEGER NOT NULL DEFAULT 0,
		last_used_at INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_app_usage_rank
		ON app_usage (launch_count DESC, last_used_at DESC);`,
	`CREATE TABLE IF NOT EXISTS app_latch (
		query_prefix TEXT PRIMARY KEY,
		app_path TEXT NOT NULL,
		updated_at INTEGER NOT NULL
	);`,
	`CREATE TABLE IF NOT EXISTS vault_projects (
		id TEXT PRIMARY KEY,
		department TEXT NOT NULL,
		project TEXT NOT NULL,
		dir_path TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_vault_projects_dept_proj
		ON vault_projects (department, project, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_vault_projects_created
		ON vault_projects (created_at DESC);`,
	`CREATE TABLE IF NOT EXISTS vault_docs (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL REFERENCES vault_projects(id) ON DELETE CASCADE,
		doc_name TEXT NOT NULL,
		ext TEXT NOT NULL,
		active_version_id TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL,
		UNIQUE(project_id, doc_name, ext)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_vault_docs_project_updated
		ON vault_docs (project_id, updated_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_vault_docs_updated
		ON vault_docs (updated_at DESC);`,
	`CREATE TABLE IF NOT EXISTS vault_versions (
		id TEXT PRIMARY KEY,
		doc_id TEXT NOT NULL REFERENCES vault_docs(id) ON DELETE CASCADE,
		version_label TEXT NOT NULL,
		file_path TEXT NOT NULL UNIQUE,
		note TEXT NOT NULL DEFAULT '',
		file_size INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_vault_versions_doc_created
		ON vault_versions (doc_id, created_at DESC);`,
	`CREATE TABLE IF NOT EXISTS todos (
		id TEXT PRIMARY KEY,
		title TEXT NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'todo',
		source_type TEXT NOT NULL DEFAULT 'manual',
		source_ref TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		completed_at INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE INDEX IF NOT EXISTS idx_todos_status_created
		ON todos (status, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_todos_created
		ON todos (created_at DESC);`,
	`CREATE TABLE IF NOT EXISTS todo_attachments (
		id TEXT PRIMARY KEY,
		todo_id TEXT NOT NULL REFERENCES todos(id) ON DELETE CASCADE,
		kind TEXT NOT NULL,
		label TEXT NOT NULL,
		target TEXT NOT NULL,
		managed INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_todo_attachments_todo_created
		ON todo_attachments (todo_id, created_at ASC);`,
	`CREATE TABLE IF NOT EXISTS favorites (
		id TEXT PRIMARY KEY,
		platform TEXT NOT NULL,
		title TEXT NOT NULL,
		author TEXT NOT NULL DEFAULT '',
		url TEXT NOT NULL,
		canonical_url TEXT NOT NULL,
		cover_url TEXT NOT NULL DEFAULT '',
		note TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'unread',
		collected_at INTEGER NOT NULL,
		last_reminded_at INTEGER NOT NULL DEFAULT 0,
		UNIQUE(platform, canonical_url)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_favorites_status_collected
		ON favorites (status, collected_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_favorites_platform_collected
		ON favorites (platform, collected_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_favorites_collected
		ON favorites (collected_at DESC);`,
	`CREATE TABLE IF NOT EXISTS plugins_state (
		plugin_id TEXT PRIMARY KEY,
		enabled INTEGER NOT NULL DEFAULT 1,
		install_path TEXT NOT NULL,
		is_builtin INTEGER NOT NULL DEFAULT 0,
		installed_at INTEGER NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_plugins_state_installed
		ON plugins_state (installed_at ASC);`,
	`CREATE TABLE IF NOT EXISTS plugin_kv (
		plugin_id TEXT NOT NULL,
		key TEXT NOT NULL,
		value TEXT NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (plugin_id, key)
	);`,
}

// Store manages read/write split SQLite WAL pools and an even-steady /
// odd-in-flight Seqlock generation counter for snapshot cache coherence.
type Store struct {
	dataDir        string
	attachmentsDir string
	pluginsDir     string
	dbPath         string

	writeMu sync.Mutex
	writeDB *sql.DB
	readDB  *sql.DB

	gen    atomic.Uint64
	closed atomic.Bool
}

// Open initializes the workspace directories, opens WAL read/write SQLite pools,
// and applies the complete schema migration inside an immediate transaction.
func Open(dataDir string) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("store: dataDir must not be empty")
	}

	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("store: resolve dataDir: %w", err)
	}

	attachmentsDir := filepath.Join(absDir, "attachments")
	pluginsDir := filepath.Join(absDir, "plugins")
	for _, dir := range []string{absDir, attachmentsDir, pluginsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("store: create directory %q: %w", dir, err)
		}
	}

	dbPath := filepath.Join(absDir, DBFileName)
	if err := migrateLegacyDBFileInDir(absDir, dbPath); err != nil {
		return nil, fmt.Errorf("store: migrate legacy database: %w", err)
	}
	writeURI := sqliteFileURI(dbPath, writeURIQuery)
	readURI := sqliteFileURI(dbPath, readURIQuery)

	writeDB, err := sql.Open("sqlite", writeURI)
	if err != nil {
		return nil, fmt.Errorf("store: open writeDB: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)
	writeDB.SetConnMaxIdleTime(0)

	if err := initAndMigrateWriteDB(writeDB); err != nil {
		_ = writeDB.Close()
		return nil, err
	}

	readDB, err := sql.Open("sqlite", readURI)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: open readDB: %w", err)
	}
	readPoolSize := max(4, runtime.NumCPU())
	readDB.SetMaxOpenConns(readPoolSize)
	readDB.SetMaxIdleConns(readPoolSize)
	readDB.SetConnMaxLifetime(0)
	readDB.SetConnMaxIdleTime(0)

	if err := verifyReadDB(readDB); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, err
	}

	s := &Store{
		dataDir:        absDir,
		attachmentsDir: attachmentsDir,
		pluginsDir:     pluginsDir,
		dbPath:         dbPath,
		writeDB:        writeDB,
		readDB:         readDB,
	}
	s.gen.Store(initialSteadyGen)
	return s, nil
}

// migrateLegacyDBFileInDir upgrades an existing legacy mybox.db (+ WAL/SHM sidecars)
// inside dataDir to latch.db when latch.db does not yet exist.
func migrateLegacyDBFileInDir(absDir, dbPath string) error {
	if _, err := os.Stat(dbPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	legacyDB := filepath.Join(absDir, LegacyDBFileName)
	if _, err := os.Stat(legacyDB); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	if err := os.Rename(legacyDB, dbPath); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		oldSidecar := legacyDB + suffix
		if _, err := os.Stat(oldSidecar); err == nil {
			_ = os.Rename(oldSidecar, dbPath+suffix)
		}
	}
	return nil
}

// MigrateManagedPaths rewrites persisted internal paths (managed todo screenshot attachments
// and installed plugin paths) from oldDataDir to this store's current DataDir after a
// cross-directory data migration (e.g. legacy MyBox -> Latch).
func (s *Store) MigrateManagedPaths(oldDataDir string) error {
	if s == nil || strings.TrimSpace(oldDataDir) == "" {
		return nil
	}
	oldAbs, err := filepath.Abs(strings.TrimSpace(oldDataDir))
	if err != nil {
		return err
	}
	oldClean := filepath.Clean(oldAbs)
	newClean := filepath.Clean(s.dataDir)
	if strings.EqualFold(oldClean, newClean) && oldClean == newClean {
		return nil
	}

	oldAttDir := filepath.Join(oldClean, "attachments")
	newAttDir := s.attachmentsDir

	return s.WithTx(func(tx *sql.Tx) error {
		// 1. Rewrite managed todo screenshot targets inside <oldDataDir>/attachments.
		type attRow struct {
			id     string
			target string
		}
		attRows, err := tx.Query(`SELECT id, target FROM todo_attachments WHERE managed = 1`)
		if err != nil {
			return err
		}
		var attUpdates []attRow
		for attRows.Next() {
			var id, target string
			if err := attRows.Scan(&id, &target); err != nil {
				attRows.Close()
				return err
			}
			if rewritten, ok := rewritePathPrefix(target, oldAttDir, newAttDir); ok {
				attUpdates = append(attUpdates, attRow{id: id, target: rewritten})
			}
		}
		if err := attRows.Err(); err != nil {
			attRows.Close()
			return err
		}
		attRows.Close()

		for _, u := range attUpdates {
			if _, err := tx.Exec(`UPDATE todo_attachments SET target = ? WHERE id = ?`, u.target, u.id); err != nil {
				return err
			}
		}

		// 2. Rewrite plugin install paths rooted under <oldDataDir>.
		type pluginRow struct {
			id   string
			path string
		}
		pRows, err := tx.Query(`SELECT plugin_id, install_path FROM plugins_state`)
		if err != nil {
			return err
		}
		var pUpdates []pluginRow
		for pRows.Next() {
			var id, installPath string
			if err := pRows.Scan(&id, &installPath); err != nil {
				pRows.Close()
				return err
			}
			if rewritten, ok := rewritePathPrefix(installPath, oldClean, newClean); ok {
				pUpdates = append(pUpdates, pluginRow{id: id, path: rewritten})
			}
		}
		if err := pRows.Err(); err != nil {
			pRows.Close()
			return err
		}
		pRows.Close()

		for _, u := range pUpdates {
			if _, err := tx.Exec(`UPDATE plugins_state SET install_path = ? WHERE plugin_id = ?`, u.path, u.id); err != nil {
				return err
			}
		}
		return nil
	})
}

func rewritePathPrefix(rawPath, oldBase, newBase string) (string, bool) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", false
	}
	cleanPath := filepath.Clean(trimmed)
	cleanOld := filepath.Clean(oldBase)

	rel, err := filepath.Rel(cleanOld, cleanPath)
	if err != nil && runtime.GOOS == "windows" {
		if strings.HasPrefix(strings.ToLower(cleanPath), strings.ToLower(cleanOld+string(os.PathSeparator))) {
			rel = cleanPath[len(cleanOld)+1:]
			err = nil
		}
	}
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.Join(newBase, rel), true
}

func initAndMigrateWriteDB(writeDB *sql.DB) error {
	const maxAttempts = 25
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		lastErr = func() error {
			if _, err := writeDB.Exec(`
				PRAGMA busy_timeout = 5000;
				PRAGMA journal_mode = WAL;
				PRAGMA synchronous = NORMAL;
				PRAGMA foreign_keys = ON;
			`); err != nil {
				return fmt.Errorf("store: configure writeDB pragmas: %w", err)
			}

			// writeURI includes _txlock=immediate, so Begin() executes BEGIN IMMEDIATE.
			tx, err := writeDB.Begin()
			if err != nil {
				return fmt.Errorf("store: begin migration tx: %w", err)
			}
			committed := false
			defer func() {
				if !committed {
					_ = tx.Rollback()
				}
			}()

			if _, err := tx.Exec(schemaV1Statements[0]); err != nil {
				return fmt.Errorf("store: ensure schema_migrations: %w", err)
			}

			var version int
			if err := tx.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
				return fmt.Errorf("store: read schema version: %w", err)
			}

			if version < currentSchemaVersion {
				for _, stmt := range schemaV1Statements[1:] {
					if _, err := tx.Exec(stmt); err != nil {
						return fmt.Errorf("store: apply migration ddl: %w", err)
					}
				}
				if _, err := tx.Exec(
					`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
					currentSchemaVersion,
					time.Now().UnixMilli(),
				); err != nil {
					return fmt.Errorf("store: record schema version: %w", err)
				}
			}

			if err := tx.Commit(); err != nil {
				return fmt.Errorf("store: commit migration tx: %w", err)
			}
			committed = true
			return nil
		}()

		if lastErr == nil {
			return nil
		}
		if !isTransientBusyError(lastErr) {
			return lastErr
		}
		time.Sleep(time.Duration(5+attempt*4) * time.Millisecond)
	}
	return lastErr
}

func verifyReadDB(readDB *sql.DB) error {
	const maxAttempts = 15
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var one int
		lastErr = readDB.QueryRow(`SELECT 1`).Scan(&one)
		if lastErr == nil {
			return nil
		}
		if !isTransientBusyError(lastErr) {
			return fmt.Errorf("store: verify readDB: %w", lastErr)
		}
		time.Sleep(time.Duration(5+attempt*4) * time.Millisecond)
	}
	return fmt.Errorf("store: verify readDB: %w", lastErr)
}

func isTransientBusyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

// sqliteFileURI builds a RFC 3986 / SQLite-compliant file: URI that percent-encodes
// '%', '?', '#', spaces, and other reserved bytes while normalizing Windows drive
// (C:\...) and UNC (\\server\share\...) backslashes to forward slashes.
func sqliteFileURI(rawPath string, rawQuery string) string {
	p := rawPath
	isWinDrive := len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':'
	isWinUNC := strings.HasPrefix(p, `\\`)
	isWinExtended := strings.HasPrefix(p, `\\?\`)

	if runtime.GOOS == "windows" || isWinDrive || isWinUNC || isWinExtended {
		p = strings.ReplaceAll(p, `\`, `/`)
		if strings.HasPrefix(p, "//?/") && len(p) >= 6 && isASCIIAlpha(p[4]) && p[5] == ':' {
			p = p[4:]
		}
		if len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':' {
			p = "/" + p
		}
	}

	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}

	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len("file://") + len(p)*3 + 1 + len(rawQuery))
	b.WriteString("file://")

	hasWinDrivePrefix := len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':'
	for i := 0; i < len(p); i++ {
		ch := p[i]
		if isURIUnreserved(ch) || ch == '/' || (hasWinDrivePrefix && i == 2 && ch == ':') {
			b.WriteByte(ch)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[ch>>4])
			b.WriteByte(hexDigits[ch&0x0F])
		}
	}

	if rawQuery != "" {
		b.WriteByte('?')
		b.WriteString(rawQuery)
	}
	return b.String()
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func isURIUnreserved(c byte) bool {
	return isASCIIAlpha(c) ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// DataDir returns the resolved root data directory.
func (s *Store) DataDir() string {
	return s.dataDir
}

// AttachmentsDir returns the managed attachments directory (<dataDir>/attachments).
func (s *Store) AttachmentsDir() string {
	return s.attachmentsDir
}

// PluginsDir returns the installed plugins directory (<dataDir>/plugins).
func (s *Store) PluginsDir() string {
	return s.pluginsDir
}

// CommitGen returns the Seqlock generation counter (even = steady state,
// odd = write transaction in flight). Initial steady-state value is 2.
func (s *Store) CommitGen() uint64 {
	return s.gen.Load()
}

// BumpGen advances the generation counter by one full steady-state step (+2)
// for external non-SQL mutations without breaking parity of any active write.
func (s *Store) BumpGen() {
	s.gen.Add(2)
}

// WithTx executes fn inside a serialized write transaction (BEGIN IMMEDIATE).
// The Seqlock generation transitions to odd before starting the transaction and
// advances to the next even steady state only after Commit (or Rollback) completes.
func (s *Store) WithTx(fn func(tx *sql.Tx) error) error {
	if fn == nil {
		return errors.New("store: nil transaction callback")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.closed.Load() {
		return sql.ErrConnDone
	}

	s.gen.Add(1)
	defer s.gen.Add(1)

	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// ExecWrite executes a single mutating SQL statement under the write lock
// while advancing the Seqlock generation (even -> odd -> next even).
func (s *Store) ExecWrite(query string, args ...any) (sql.Result, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.closed.Load() {
		return nil, sql.ErrConnDone
	}

	s.gen.Add(1)
	defer s.gen.Add(1)

	return s.writeDB.Exec(query, args...)
}

// ReadDB returns the read-only SQLite connection pool (query_only=ON).
func (s *Store) ReadDB() *sql.DB {
	return s.readDB
}

// Query executes a read-only SQL query against readDB.
func (s *Store) Query(query string, args ...any) (*sql.Rows, error) {
	return s.readDB.Query(query, args...)
}

// QueryRow executes a read-only single-row SQL query against readDB.
func (s *Store) QueryRow(query string, args ...any) *sql.Row {
	return s.readDB.QueryRow(query, args...)
}

// GetSetting reads a single setting value from the authoritative settings table.
func (s *Store) GetSetting(key string) (string, bool, error) {
	var val string
	err := s.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// SetSetting inserts or updates a setting key/value pair via ExecWrite.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.ExecWrite(
		`INSERT INTO settings (key, value, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at`,
		key,
		value,
		time.Now().UnixMilli(),
	)
	return err
}

// GetAllSettings returns a copy of all persisted key/value settings.
func (s *Store) GetAllSettings() (map[string]string, error) {
	rows, err := s.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Close truncates the WAL journal and closes both read and write pools.
// Safe and idempotent across repeated or concurrent invocations.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.closed.Swap(true) {
		return nil
	}

	if s.writeDB != nil {
		_, _ = s.writeDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}

	var errs []error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.writeDB != nil {
		_, _ = s.writeDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		if err := s.writeDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
