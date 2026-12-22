package favorites

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/1518830942/latch/internal/netutil"
	"github.com/1518830942/latch/internal/osopen"
	"github.com/1518830942/latch/internal/pinyin"
	"github.com/1518830942/latch/internal/snapcache"
	"github.com/1518830942/latch/internal/store"
	"golang.org/x/net/html"
)

const (
	// DustyThreshold is the strict 7-day unread duration required before an item is flagged as dusty.
	DustyThreshold = 7 * 24 * time.Hour

	StatusUnread = "unread"
	StatusRead   = "read"

	FilterStatusAll   = "all"
	FilterStatusDusty = "dusty"

	maxRemoteHTMLBytes   = 512 * 1024
	maxBookmarkFileBytes = 32 * 1024 * 1024
	maxRedirects         = 8
)

var (
	ErrNotFound      = errors.New("收藏条目不存在")
	ErrNoValidURL    = errors.New("未识别到有效的 http 或 https 链接")
	ErrInvalidStatus = errors.New("无效的收藏状态，仅支持 unread 或 read")
	ErrNoTodoBridge  = errors.New("待办服务未连接")
)

var idSeq atomic.Uint64

// TodoBridge decouples favorites from todo.Service while matching its exact signature.
type TodoBridge interface {
	CreateTodoWithURL(title, note, sourceType, sourceRef, urlLabel, targetURL string) (string, error)
}

// Item represents a collected article, note, or video link with real-time 7-day dusty status.
type Item struct {
	ID             string
	Platform       string // "douyin" | "zhihu" | "xiaohongshu" | "other"
	Title          string
	Author         string
	URL            string
	CanonicalURL   string
	CoverURL       string
	Note           string
	Status         string // "unread" | "read"
	CollectedAt    int64
	LastRemindedAt int64
	DaysIdle       int
	IsDusty        bool
}

// ListFilter specifies status, platform, and pinyin/keyword search filters.
type ListFilter struct {
	Status   string // "" | "all" | "unread" | "read" | "dusty"
	Platform string
	Query    string
}

// ListResult returns matched items alongside global status counters.
type ListResult struct {
	Items       []Item
	UnreadCount int
	ReadCount   int
	DustyCount  int
}

// ImportSummary reports batch or single-paste deduplication counts.
type ImportSummary struct {
	Added   int
	Updated int
	Skipped int
}

// Options configures network fetching and deterministic clock injection.
type Options struct {
	HTTPClient      *http.Client
	SkipRemoteFetch bool
	Now             func() time.Time
}

type indexedItem struct {
	raw         Item
	titleTok    pinyin.Tokens
	authorTok   pinyin.Tokens
	noteTok     pinyin.Tokens
	platformTok pinyin.Tokens
	urlLower    string
}

type remoteMeta struct {
	title    string
	author   string
	coverURL string
}

type parsedCandidate struct {
	rawURL       string
	canonicalURL string
	platform     string
	titleHint    string
}

// Service manages multi-platform content favorites, deduplication, bookmark import, and 7-day dusty reminders.
type Service struct {
	st              *store.Store
	todoBridge      TodoBridge
	customClient    *http.Client
	directClient    *http.Client
	proxyClient     *http.Client
	skipRemoteFetch bool
	nowFn           func() time.Time
	mirror          *snapcache.Mirror[[]indexedItem]
}

// New initializes the favorites service backed by SQLite WAL and a Seqlock snapshot mirror.
func New(st *store.Store, todoBridge TodoBridge, opts Options) *Service {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	svc := &Service{
		st:              st,
		todoBridge:      todoBridge,
		customClient:    opts.HTTPClient,
		directClient:    netutil.DirectClient(8 * time.Second),
		proxyClient:     netutil.ProxyClient(10 * time.Second),
		skipRemoteFetch: opts.SkipRemoteFetch,
		nowFn:           nowFn,
	}

	genFn := func() uint64 {
		if st == nil {
			return 0
		}
		return st.CommitGen()
	}
	svc.mirror = snapcache.NewMirror(genFn, svc.loadAllIndexed)
	return svc
}

func (s *Service) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func hydrateItem(raw Item, now time.Time) Item {
	out := raw
	age := now.Sub(time.Unix(out.CollectedAt, 0))
	out.DaysIdle = max(0, int(age/(24*time.Hour)))
	out.IsDusty = out.Status == StatusUnread && age >= DustyThreshold
	return out
}

func buildIndexedItem(raw Item) indexedItem {
	return indexedItem{
		raw:         raw,
		titleTok:    pinyin.Build(raw.Title),
		authorTok:   pinyin.Build(raw.Author),
		noteTok:     pinyin.Build(raw.Note),
		platformTok: pinyin.Build(platformSearchText(raw.Platform)),
		urlLower:    strings.ToLower(raw.URL),
	}
}

func platformSearchText(platform string) string {
	switch platform {
	case netutil.PlatformDouyin:
		return "抖音 douyin"
	case netutil.PlatformZhihu:
		return "知乎 zhihu"
	case netutil.PlatformXiaohongshu:
		return "小红书 xiaohongshu xhs"
	default:
		return "其他网页 other"
	}
}

func platformDisplayName(platform string) string {
	switch platform {
	case netutil.PlatformDouyin:
		return "抖音"
	case netutil.PlatformZhihu:
		return "知乎"
	case netutil.PlatformXiaohongshu:
		return "小红书"
	default:
		return "网页"
	}
}

func (s *Service) loadAllIndexed() ([]indexedItem, error) {
	if s.st == nil {
		return nil, errors.New("favorites: store is nil")
	}
	rows, err := s.st.Query(`
		SELECT id, platform, title, author, url, canonical_url, cover_url, note, status, collected_at, last_reminded_at
		FROM favorites
		ORDER BY collected_at DESC, id DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []indexedItem
	for rows.Next() {
		var it Item
		if err := rows.Scan(
			&it.ID,
			&it.Platform,
			&it.Title,
			&it.Author,
			&it.URL,
			&it.CanonicalURL,
			&it.CoverURL,
			&it.Note,
			&it.Status,
			&it.CollectedAt,
			&it.LastRemindedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, buildIndexedItem(it))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// AddFromText extracts one or more URLs (including spaceless Douyin/Xiaohongshu/Zhihu share commands),
// preserves any user-supplied extraNote, optionally fetches missing HTML metadata safely, and
// upserts idempotently by (platform, canonical_url).
func (s *Service) AddFromText(rawText, extraNote string, allowOtherPlatform bool) (ImportSummary, []Item, error) {
	if s.st == nil {
		return ImportSummary{}, nil, errors.New("存储服务未初始化")
	}

	safeText := strings.ToValidUTF8(rawText, "")
	allURLs := netutil.ExtractURLs(safeText)
	if len(allURLs) == 0 {
		return ImportSummary{}, nil, ErrNoValidURL
	}

	rawPairs := extractURLAndHintPairs(safeText, allURLs)

	var summary ImportSummary
	seenInBatch := make(map[string]struct{}, len(rawPairs))
	candidates := make([]parsedCandidate, 0, len(rawPairs))

	for _, pair := range rawPairs {
		platform := netutil.DetectCNPlatform(pair.rawURL)
		if platform == "" {
			summary.Skipped++
			continue
		}
		if platform == netutil.PlatformOther && !allowOtherPlatform {
			summary.Skipped++
			continue
		}
		canon, err := netutil.CanonicalizeURL(pair.rawURL)
		if err != nil {
			summary.Skipped++
			continue
		}
		dedupKey := platform + "\x00" + canon
		if _, dup := seenInBatch[dedupKey]; dup {
			summary.Skipped++
			continue
		}
		seenInBatch[dedupKey] = struct{}{}
		candidates = append(candidates, parsedCandidate{
			rawURL:       pair.rawURL,
			canonicalURL: canon,
			platform:     platform,
			titleHint:    pair.titleHint,
		})
	}

	if len(candidates) == 0 {
		return summary, nil, nil
	}

	// Pre-check snapshot outside write lock to avoid unnecessary outbound HTTP fetches for known URLs.
	existingSnap := s.snapshotCanonicalSet()
	metas := make([]remoteMeta, len(candidates))
	for i, cand := range candidates {
		if cand.titleHint != "" || s.skipRemoteFetch {
			continue
		}
		if existingSnap[cand.platform+"\x00"+cand.canonicalURL] {
			continue
		}
		metas[i] = s.fetchRemoteMeta(cand.rawURL)
	}

	cleanNote := strings.TrimSpace(strings.ToValidUTF8(extraNote, ""))
	now := s.now()
	nowUnix := now.Unix()
	savedItems := make([]Item, 0, len(candidates))

	err := s.st.WithTx(func(tx *sql.Tx) error {
		for i, cand := range candidates {
			meta := metas[i]
			resolvedTitle := strings.TrimSpace(cand.titleHint)
			if resolvedTitle == "" {
				resolvedTitle = strings.TrimSpace(meta.title)
			}
			if resolvedTitle == "" {
				resolvedTitle = fallbackTitleFromURL(cand.canonicalURL)
			}

			var existing Item
			scanErr := tx.QueryRow(`
				SELECT id, platform, title, author, url, canonical_url, cover_url, note, status, collected_at, last_reminded_at
				FROM favorites
				WHERE platform = ? AND canonical_url = ?
			`, cand.platform, cand.canonicalURL).Scan(
				&existing.ID,
				&existing.Platform,
				&existing.Title,
				&existing.Author,
				&existing.URL,
				&existing.CanonicalURL,
				&existing.CoverURL,
				&existing.Note,
				&existing.Status,
				&existing.CollectedAt,
				&existing.LastRemindedAt,
			)

			if scanErr == nil {
				changed := false
				nextNote := existing.Note
				if strings.TrimSpace(existing.Note) == "" && cleanNote != "" {
					nextNote = cleanNote
					changed = true
				}
				nextCover := existing.CoverURL
				if strings.TrimSpace(existing.CoverURL) == "" && meta.coverURL != "" {
					nextCover = meta.coverURL
					changed = true
				}
				nextAuthor := existing.Author
				if strings.TrimSpace(existing.Author) == "" && meta.author != "" {
					nextAuthor = meta.author
					changed = true
				}

				if changed {
					if _, err := tx.Exec(`
						UPDATE favorites
						SET note = ?, cover_url = ?, author = ?
						WHERE id = ?
					`, nextNote, nextCover, nextAuthor, existing.ID); err != nil {
						return err
					}
					existing.Note = nextNote
					existing.CoverURL = nextCover
					existing.Author = nextAuthor
					summary.Updated++
				} else {
					summary.Skipped++
				}
				savedItems = append(savedItems, hydrateItem(existing, now))
				continue
			}

			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}

			item := Item{
				ID:             newFavoriteID(now),
				Platform:       cand.platform,
				Title:          resolvedTitle,
				Author:         meta.author,
				URL:            cand.rawURL,
				CanonicalURL:   cand.canonicalURL,
				CoverURL:       meta.coverURL,
				Note:           cleanNote,
				Status:         StatusUnread,
				CollectedAt:    nowUnix,
				LastRemindedAt: 0,
			}
			if _, err := tx.Exec(`
				INSERT INTO favorites (
					id, platform, title, author, url, canonical_url, cover_url, note, status, collected_at, last_reminded_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`,
				item.ID,
				item.Platform,
				item.Title,
				item.Author,
				item.URL,
				item.CanonicalURL,
				item.CoverURL,
				item.Note,
				item.Status,
				item.CollectedAt,
				item.LastRemindedAt,
			); err != nil {
				return err
			}
			summary.Added++
			savedItems = append(savedItems, hydrateItem(item, now))
		}
		return nil
	})
	if err != nil {
		return ImportSummary{}, nil, err
	}

	return summary, savedItems, nil
}

type urlHintPair struct {
	rawURL    string
	titleHint string
}

func extractURLAndHintPairs(safeText string, allURLs []string) []urlHintPair {
	if len(allURLs) == 1 {
		u := allURLs[0]
		platform := netutil.DetectCNPlatform(u)
		hint := ""
		if platform == netutil.PlatformDouyin || platform == netutil.PlatformZhihu || platform == netutil.PlatformXiaohongshu {
			if _, _, h, ok := netutil.DetectCNShareCopy(safeText); ok {
				hint = h
			}
		} else {
			hint = cleanPlainTitleHint(safeText, u)
		}
		return []urlHintPair{{rawURL: u, titleHint: hint}}
	}

	var pairs []urlHintPair
	lines := strings.Split(safeText, "\n")
	for _, line := range lines {
		lineURLs := netutil.ExtractURLs(line)
		if len(lineURLs) == 0 {
			continue
		}
		if len(lineURLs) == 1 {
			u := lineURLs[0]
			platform := netutil.DetectCNPlatform(u)
			hint := ""
			if platform == netutil.PlatformDouyin || platform == netutil.PlatformZhihu || platform == netutil.PlatformXiaohongshu {
				if _, _, h, ok := netutil.DetectCNShareCopy(line); ok {
					hint = h
				}
			} else {
				hint = cleanPlainTitleHint(line, u)
			}
			pairs = append(pairs, urlHintPair{rawURL: u, titleHint: hint})
			continue
		}
		for _, u := range lineURLs {
			pairs = append(pairs, urlHintPair{rawURL: u})
		}
	}

	if len(pairs) == 0 {
		for _, u := range allURLs {
			pairs = append(pairs, urlHintPair{rawURL: u})
		}
	}
	return pairs
}

func cleanPlainTitleHint(text, rawURL string) string {
	rest := strings.ReplaceAll(text, rawURL, " ")
	rest = strings.Join(strings.Fields(rest), " ")
	rest = strings.Trim(rest, " \t\r\n，。！？、；：,.!?;:-—｜|\"'“”‘’[]【】()")
	return truncateRunes(rest, 140)
}

func (s *Service) snapshotCanonicalSet() map[string]bool {
	items, _, err := s.mirror.Load()
	if err != nil || len(items) == 0 {
		return nil
	}
	out := make(map[string]bool, len(items))
	for i := range items {
		out[items[i].raw.Platform+"\x00"+items[i].raw.CanonicalURL] = true
	}
	return out
}

// ImportBookmarksFile reads a browser-exported Netscape HTML bookmarks file and batch-imports it in one transaction.
func (s *Service) ImportBookmarksFile(filePath string, allowOther bool) (ImportSummary, error) {
	cleaned := filepath.Clean(strings.TrimSpace(filePath))
	if cleaned == "" || cleaned == "." {
		return ImportSummary{}, errors.New("书签文件路径不能为空")
	}
	f, err := os.Open(cleaned)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("无法打开书签文件: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return ImportSummary{}, fmt.Errorf("无法读取书签文件信息: %w", err)
	}
	if info.IsDir() {
		return ImportSummary{}, errors.New("目标路径是文件夹而非书签 HTML 文件")
	}
	if info.Size() > maxBookmarkFileBytes {
		return ImportSummary{}, errors.New("书签文件体积超过 32MB 安全上限")
	}

	rawBytes, err := io.ReadAll(io.LimitReader(f, maxBookmarkFileBytes))
	if err != nil {
		return ImportSummary{}, fmt.Errorf("读取书签文件失败: %w", err)
	}
	return s.ImportBookmarksHTML(string(rawBytes), allowOther)
}

type bookmarkEntry struct {
	rawURL       string
	canonicalURL string
	platform     string
	title        string
}

// ImportBookmarksHTML parses <a href="...">标题</a> tags via golang.org/x/net/html and imports them
// atomically inside a single SQLite write transaction with microsecond in-memory deduplication.
func (s *Service) ImportBookmarksHTML(htmlContent string, allowOther bool) (ImportSummary, error) {
	if s.st == nil {
		return ImportSummary{}, errors.New("存储服务未初始化")
	}

	safeHTML := strings.ToValidUTF8(htmlContent, "")
	var summary ImportSummary
	var entries []bookmarkEntry

	tok := html.NewTokenizer(strings.NewReader(safeHTML))
	inAnchor := false
	var curHref string
	var curText strings.Builder

	flushAnchor := func() {
		if !inAnchor {
			return
		}
		inAnchor = false
		href := strings.TrimSpace(curHref)
		title := collapseSpace(curText.String())
		curHref = ""
		curText.Reset()

		if href == "" {
			return
		}
		platform := netutil.DetectCNPlatform(href)
		if platform == "" {
			summary.Skipped++
			return
		}
		if platform == netutil.PlatformOther && !allowOther {
			summary.Skipped++
			return
		}
		canon, err := netutil.CanonicalizeURL(href)
		if err != nil {
			summary.Skipped++
			return
		}
		if title == "" {
			title = fallbackTitleFromURL(canon)
		} else {
			title = truncateRunes(title, 200)
		}
		entries = append(entries, bookmarkEntry{
			rawURL:       href,
			canonicalURL: canon,
			platform:     platform,
			title:        title,
		})
	}

	for {
		tt := tok.Next()
		if tt == html.ErrorToken {
			flushAnchor()
			break
		}
		switch tt {
		case html.StartTagToken, html.SelfClosingTagToken:
			tn, hasAttr := tok.TagName()
			tag := string(tn)
			if tag == "a" {
				flushAnchor()
				var href string
				for hasAttr {
					var k, v []byte
					k, v, hasAttr = tok.TagAttr()
					if string(k) == "href" {
						href = string(v)
						break
					}
				}
				if tt == html.StartTagToken {
					inAnchor = true
					curHref = href
					curText.Reset()
				} else if strings.TrimSpace(href) != "" {
					inAnchor = true
					curHref = href
					flushAnchor()
				}
			} else if inAnchor && (tag == "dt" || tag == "dl" || tag == "p") {
				// Defensive close for unclosed <A> tags in malformed legacy bookmark exports.
				flushAnchor()
			}
		case html.TextToken:
			if inAnchor {
				curText.Write(tok.Text())
			}
		case html.EndTagToken:
			tn, _ := tok.TagName()
			if string(tn) == "a" && inAnchor {
				flushAnchor()
			}
		}
	}

	if len(entries) == 0 {
		return summary, nil
	}

	now := s.now()
	nowUnix := now.Unix()

	err := s.st.WithTx(func(tx *sql.Tx) error {
		known := make(map[string]struct{}, len(entries)+64)
		rows, err := tx.Query(`SELECT platform, canonical_url FROM favorites`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var p, c string
			if err := rows.Scan(&p, &c); err != nil {
				_ = rows.Close()
				return err
			}
			known[p+"\x00"+c] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		stmt, err := tx.Prepare(`
			INSERT INTO favorites (
				id, platform, title, author, url, canonical_url, cover_url, note, status, collected_at, last_reminded_at
			) VALUES (?, ?, ?, '', ?, ?, '', '', ?, ?, 0)
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for _, e := range entries {
			key := e.platform + "\x00" + e.canonicalURL
			if _, exists := known[key]; exists {
				summary.Skipped++
				continue
			}
			if _, err := stmt.Exec(
				newFavoriteID(now),
				e.platform,
				e.title,
				e.rawURL,
				e.canonicalURL,
				StatusUnread,
				nowUnix,
			); err != nil {
				return err
			}
			known[key] = struct{}{}
			summary.Added++
		}
		return nil
	})
	if err != nil {
		return ImportSummary{}, err
	}
	return summary, nil
}

// List returns filtered, pinyin-ranked favorites and global status counters from the Seqlock snapshot mirror.
func (s *Service) List(filter ListFilter) (ListResult, error) {
	indexed, _, err := s.mirror.Load()
	if err != nil {
		return ListResult{}, err
	}

	now := s.now()
	statusFilter := strings.ToLower(strings.TrimSpace(filter.Status))
	platformFilter := strings.ToLower(strings.TrimSpace(filter.Platform))
	rawQuery := strings.TrimSpace(filter.Query)
	pq := pinyin.PrepareQuery(rawQuery)
	hasQuery := pq.Norm != ""

	type scoredItem struct {
		item  Item
		score int
	}

	var res ListResult
	matched := make([]scoredItem, 0, len(indexed))

	for i := range indexed {
		entry := &indexed[i]
		item := hydrateItem(entry.raw, now)

		if item.Status == StatusRead {
			res.ReadCount++
		} else {
			res.UnreadCount++
		}
		if item.IsDusty {
			res.DustyCount++
		}

		if platformFilter != "" && platformFilter != FilterStatusAll && !strings.EqualFold(item.Platform, platformFilter) {
			continue
		}

		switch statusFilter {
		case "", FilterStatusAll:
		case StatusUnread:
			if item.Status != StatusUnread {
				continue
			}
		case StatusRead:
			if item.Status != StatusRead {
				continue
			}
		case FilterStatusDusty:
			if !item.IsDusty {
				continue
			}
		default:
			continue
		}

		score := 0
		if hasQuery {
			best := 0
			if sc, ok := pinyin.MatchTokens(pq, entry.titleTok); ok {
				best = max(best, sc+40)
			}
			if sc, ok := pinyin.MatchTokens(pq, entry.noteTok); ok {
				best = max(best, sc+15)
			}
			if sc, ok := pinyin.MatchTokens(pq, entry.authorTok); ok {
				best = max(best, sc+10)
			}
			if sc, ok := pinyin.MatchTokens(pq, entry.platformTok); ok {
				best = max(best, sc)
			}
			if best == 0 && strings.Contains(entry.urlLower, pq.Norm) {
				best = 800
			}
			if best == 0 {
				continue
			}
			score = best
		}

		matched = append(matched, scoredItem{
			item:  item,
			score: score,
		})
	}

	if hasQuery {
		slices.SortStableFunc(matched, func(a, b scoredItem) int {
			if a.score != b.score {
				if a.score > b.score {
					return -1
				}
				return 1
			}
			if a.item.CollectedAt != b.item.CollectedAt {
				if a.item.CollectedAt > b.item.CollectedAt {
					return -1
				}
				return 1
			}
			return 0
		})
	}

	res.Items = make([]Item, len(matched))
	for i := range matched {
		res.Items[i] = matched[i].item
	}
	return res, nil
}

// Get retrieves a single favorite item by ID with hydrated DaysIdle and IsDusty fields.
func (s *Service) Get(id string) (Item, bool, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return Item{}, false, nil
	}
	indexed, _, err := s.mirror.Load()
	if err != nil {
		return Item{}, false, err
	}
	now := s.now()
	for i := range indexed {
		if indexed[i].raw.ID == cleanID {
			return hydrateItem(indexed[i].raw, now), true, nil
		}
	}
	return Item{}, false, nil
}

// MarkStatus sets an item's status to "unread" or "read".
func (s *Service) MarkStatus(id, status string) error {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return ErrNotFound
	}
	cleanStatus := strings.ToLower(strings.TrimSpace(status))
	if cleanStatus != StatusUnread && cleanStatus != StatusRead {
		return ErrInvalidStatus
	}
	res, err := s.st.ExecWrite(`UPDATE favorites SET status = ? WHERE id = ?`, cleanStatus, cleanID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateNote updates the user note of an existing favorite item.
func (s *Service) UpdateNote(id, note string) error {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return ErrNotFound
	}
	cleanNote := strings.TrimSpace(strings.ToValidUTF8(note, ""))
	res, err := s.st.ExecWrite(`UPDATE favorites SET note = ? WHERE id = ?`, cleanNote, cleanID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkReminded records last_reminded_at for one or more dusty items.
func (s *Service) MarkReminded(ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	ts := s.now().Unix()
	return s.st.WithTx(func(tx *sql.Tx) error {
		for _, id := range ids {
			cleanID := strings.TrimSpace(id)
			if cleanID == "" {
				continue
			}
			if _, err := tx.Exec(`UPDATE favorites SET last_reminded_at = ? WHERE id = ?`, ts, cleanID); err != nil {
				return err
			}
		}
		return nil
	})
}

// Open launches the item's URL in the system default browser and marks it as "read".
func (s *Service) Open(id string) error {
	return s.OpenWithOptions(id, false)
}

// OpenKeepUnread launches the item's URL in the system default browser without changing its unread status.
func (s *Service) OpenKeepUnread(id string) error {
	return s.OpenWithOptions(id, true)
}

// OpenWithOptions launches the item's URL via osopen.OpenURL and marks it "read" unless keepUnread is true.
func (s *Service) OpenWithOptions(id string, keepUnread bool) error {
	item, ok, err := s.Get(id)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	if err := osopen.OpenURL(item.URL); err != nil {
		return err
	}
	if !keepUnread && item.Status != StatusRead {
		return s.MarkStatus(item.ID, StatusRead)
	}
	return nil
}

// ConvertToTodo converts a favorite item into an actionable Todo entry carrying its original URL attachment.
func (s *Service) ConvertToTodo(id string) (string, error) {
	if s.todoBridge == nil {
		return "", ErrNoTodoBridge
	}
	item, ok, err := s.Get(id)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrNotFound
	}

	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = fallbackTitleFromURL(item.URL)
	}
	urlLabel := "打开" + platformDisplayName(item.Platform) + "原链接"
	return s.todoBridge.CreateTodoWithURL(title, item.Note, "favorite", item.ID, urlLabel, item.URL)
}

// Delete removes a favorite item by ID and returns its full pre-deletion snapshot for 7-second Undo.
func (s *Service) Delete(id string) (Item, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return Item{}, ErrNotFound
	}

	var deleted Item
	err := s.st.WithTx(func(tx *sql.Tx) error {
		scanErr := tx.QueryRow(`
			SELECT id, platform, title, author, url, canonical_url, cover_url, note, status, collected_at, last_reminded_at
			FROM favorites
			WHERE id = ?
		`, cleanID).Scan(
			&deleted.ID,
			&deleted.Platform,
			&deleted.Title,
			&deleted.Author,
			&deleted.URL,
			&deleted.CanonicalURL,
			&deleted.CoverURL,
			&deleted.Note,
			&deleted.Status,
			&deleted.CollectedAt,
			&deleted.LastRemindedAt,
		)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if scanErr != nil {
			return scanErr
		}
		_, err := tx.Exec(`DELETE FROM favorites WHERE id = ?`, cleanID)
		return err
	})
	if err != nil {
		return Item{}, err
	}
	return hydrateItem(deleted, s.now()), nil
}

// Restore reinserts a previously deleted Item snapshot (preserving ID, CollectedAt, Status, and Note) for Undo.
func (s *Service) Restore(item Item) error {
	rawURL := strings.TrimSpace(item.URL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(item.CanonicalURL)
	}
	if !netutil.IsValidHTTPURL(rawURL) {
		return ErrNoValidURL
	}

	canon := strings.TrimSpace(item.CanonicalURL)
	if canon == "" {
		var err error
		canon, err = netutil.CanonicalizeURL(rawURL)
		if err != nil {
			return err
		}
	}

	platform := strings.TrimSpace(item.Platform)
	if platform == "" {
		platform = netutil.DetectCNPlatform(rawURL)
		if platform == "" {
			platform = netutil.PlatformOther
		}
	}

	id := strings.TrimSpace(item.ID)
	if id == "" {
		id = newFavoriteID(s.now())
	}

	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = fallbackTitleFromURL(canon)
	}

	status := strings.ToLower(strings.TrimSpace(item.Status))
	if status != StatusRead {
		status = StatusUnread
	}

	collectedAt := item.CollectedAt
	if collectedAt <= 0 {
		collectedAt = s.now().Unix()
	}

	return s.st.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`DELETE FROM favorites WHERE id = ? OR (platform = ? AND canonical_url = ?)`,
			id,
			platform,
			canon,
		); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO favorites (
				id, platform, title, author, url, canonical_url, cover_url, note, status, collected_at, last_reminded_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			id,
			platform,
			title,
			strings.TrimSpace(item.Author),
			rawURL,
			canon,
			sanitizePublicImageURL(item.CoverURL),
			strings.TrimSpace(item.Note),
			status,
			collectedAt,
			item.LastRemindedAt,
		)
		return err
	})
}

func (s *Service) fetchRemoteMeta(rawURL string) remoteMeta {
	if !netutil.IsValidHTTPURL(rawURL) {
		return remoteMeta{}
	}
	parsedReqURL, err := url.Parse(rawURL)
	if err != nil || parsedReqURL.Host == "" {
		return remoteMeta{}
	}

	var baseClient *http.Client
	if s.customClient != nil {
		baseClient = s.customClient
	} else if netutil.IsDomesticURL(rawURL) {
		baseClient = s.directClient
	} else {
		baseClient = s.proxyClient
	}
	if baseClient == nil {
		return remoteMeta{}
	}

	// Enforce anti-SSRF redirect guards even when a custom test client is supplied.
	initialIsPublic := netutil.ValidatePublicHost(parsedReqURL.Host) == nil
	if s.customClient == nil && !initialIsPublic {
		return remoteMeta{}
	}

	clientCopy := *baseClient
	prevRedirect := clientCopy.CheckRedirect
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return netutil.ErrTooManyRedirects
		}
		if req == nil || req.URL == nil {
			return netutil.ErrPrivateOrInvalidHost
		}
		scheme := strings.ToLower(req.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return netutil.ErrDisallowedScheme
		}
		if initialIsPublic {
			if err := netutil.ValidatePublicHost(req.URL.Host); err != nil {
				return err
			}
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		return nil
	}

	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return remoteMeta{}
	}
	req.Header.Set("User-Agent", netutil.DefaultUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")

	resp, err := clientCopy.Do(req)
	if err != nil {
		return remoteMeta{}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return remoteMeta{}
	}

	baseURL := parsedReqURL
	if resp.Request != nil && resp.Request.URL != nil {
		baseURL = resp.Request.URL
	}

	return parseHTMLMeta(io.LimitReader(resp.Body, maxRemoteHTMLBytes), baseURL)
}

func parseHTMLMeta(r io.Reader, baseURL *url.URL) remoteMeta {
	tok := html.NewTokenizer(r)
	var ogTitle, twitterTitle, htmlTitle, author, ogImage string
	inTitle := false
	var titleBuf strings.Builder

	for {
		tt := tok.Next()
		if tt == html.ErrorToken {
			break
		}
		switch tt {
		case html.StartTagToken, html.SelfClosingTagToken:
			tn, hasAttr := tok.TagName()
			tag := string(tn)
			switch tag {
			case "title":
				if tt == html.StartTagToken && htmlTitle == "" {
					inTitle = true
					titleBuf.Reset()
				}
			case "meta":
				var prop, name, content string
				for hasAttr {
					var k, v []byte
					k, v, hasAttr = tok.TagAttr()
					switch string(k) {
					case "property":
						prop = strings.ToLower(strings.TrimSpace(string(v)))
					case "name":
						name = strings.ToLower(strings.TrimSpace(string(v)))
					case "content":
						content = strings.TrimSpace(string(v))
					}
				}
				if content == "" {
					continue
				}
				key := prop
				if key == "" {
					key = name
				}
				switch key {
				case "og:title":
					if ogTitle == "" {
						ogTitle = collapseSpace(content)
					}
				case "twitter:title":
					if twitterTitle == "" {
						twitterTitle = collapseSpace(content)
					}
				case "og:image", "twitter:image":
					if ogImage == "" {
						ogImage = resolveAndSanitizeCover(baseURL, content)
					}
				case "author", "article:author":
					if author == "" {
						author = truncateRunes(collapseSpace(content), 64)
					}
				}
			case "body":
				// Head metadata complete; stop scanning early once we have a title.
				if ogTitle != "" || htmlTitle != "" || twitterTitle != "" {
					goto done
				}
			}
		case html.TextToken:
			if inTitle {
				titleBuf.Write(tok.Text())
			}
		case html.EndTagToken:
			tn, _ := tok.TagName()
			tag := string(tn)
			if tag == "title" && inTitle {
				inTitle = false
				htmlTitle = collapseSpace(titleBuf.String())
			} else if tag == "head" {
				goto done
			}
		}
	}

done:
	bestTitle := ogTitle
	if bestTitle == "" {
		bestTitle = twitterTitle
	}
	if bestTitle == "" {
		bestTitle = htmlTitle
	}
	return remoteMeta{
		title:    truncateRunes(bestTitle, 200),
		author:   author,
		coverURL: ogImage,
	}
}

func resolveAndSanitizeCover(baseURL *url.URL, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "//") && baseURL != nil && baseURL.Scheme != "" {
		trimmed = baseURL.Scheme + ":" + trimmed
	} else if baseURL != nil && !strings.HasPrefix(strings.ToLower(trimmed), "http://") && !strings.HasPrefix(strings.ToLower(trimmed), "https://") {
		rel, err := url.Parse(trimmed)
		if err != nil {
			return ""
		}
		trimmed = baseURL.ResolveReference(rel).String()
	}
	return sanitizePublicImageURL(trimmed)
}

func sanitizePublicImageURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !netutil.IsValidHTTPURL(trimmed) {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return ""
	}
	if err := netutil.ValidatePublicHost(u.Host); err != nil {
		return ""
	}
	return trimmed
}

func fallbackTitleFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return truncateRunes(strings.TrimSpace(rawURL), 100)
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if host == "" {
		host = u.Host
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	if decoded, err := url.PathUnescape(cleanPath); err == nil && utf8.ValidString(decoded) {
		cleanPath = decoded
	}
	if cleanPath != "" && cleanPath != "/" {
		return truncateRunes(host+cleanPath, 100)
	}
	return truncateRunes(host, 100)
}

func collapseSpace(s string) string {
	clean := strings.ToValidUTF8(s, "")
	return strings.Join(strings.Fields(clean), " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(r[:maxRunes]))
}

func newFavoriteID(now time.Time) string {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	seq := idSeq.Add(1)
	return fmt.Sprintf("fav_%d_%d_%s", now.UnixNano(), seq, hex.EncodeToString(rnd[:]))
}
