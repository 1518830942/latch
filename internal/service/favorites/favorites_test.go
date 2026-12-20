package favorites

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/osopen"
	"github.com/1518830942/mybox/internal/store"
)

type mockTodoCall struct {
	title      string
	note       string
	sourceType string
	sourceRef  string
	urlLabel   string
	targetURL  string
}

type mockTodoBridge struct {
	mu    sync.Mutex
	calls []mockTodoCall
}

func (m *mockTodoBridge) CreateTodoWithURL(title, note, sourceType, sourceRef, urlLabel, targetURL string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mockTodoCall{
		title:      title,
		note:       note,
		sourceType: sourceType,
		sourceRef:  sourceRef,
		urlLabel:   urlLabel,
		targetURL:  targetURL,
	})
	return fmt.Sprintf("todo_%d", len(m.calls)), nil
}

type fakeClock struct {
	mu  sync.RWMutex
	cur time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{cur: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

func TestSpacelessShareCopyAndExtraNoteIdempotency(t *testing.T) {
	st := openTestStore(t)
	clock := newFakeClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	svc := New(st, &mockTodoBridge{}, Options{
		SkipRemoteFetch: true,
		Now:             clock.Now,
	})

	// 1. Spaceless Douyin share command + Super Input extraNote.
	douyinShare := "7.46 复制打开抖音，看看【Go 高性能无锁并发实战】https://v.douyin.com/iY8aBcD/?utm_source=copy&vd_source=xyz长按复制此条消息，打开抖音搜索，查看TA的更多作品。"
	sum, items, err := svc.AddFromText(douyinShare, "周末复盘必看", false)
	if err != nil {
		t.Fatalf("AddFromText douyin: %v", err)
	}
	if sum.Added != 1 || sum.Updated != 0 || sum.Skipped != 0 || len(items) != 1 {
		t.Fatalf("unexpected summary=%+v items=%d", sum, len(items))
	}
	got := items[0]
	if got.Platform != netutil.PlatformDouyin {
		t.Fatalf("platform = %q, want douyin", got.Platform)
	}
	if got.Title != "Go 高性能无锁并发实战" {
		t.Fatalf("title = %q, want cleaned hint", got.Title)
	}
	if got.Note != "周末复盘必看" {
		t.Fatalf("extraNote dropped: got %q", got.Note)
	}
	if got.CanonicalURL != "https://v.douyin.com/iY8aBcD/" {
		t.Fatalf("canonicalURL = %q", got.CanonicalURL)
	}

	// 2. Spaceless Xiaohongshu share command with empty note initially.
	xhsShare := "49 十分钟低卡减脂晚餐食谱https://www.xiaohongshu.com/explore/66a1b2c3?xsec_token=tok123&xhsshare=CopyLink复制后打开【小红书】查看笔记！"
	sum2, items2, err := svc.AddFromText(xhsShare, "", false)
	if err != nil {
		t.Fatalf("AddFromText xhs: %v", err)
	}
	if sum2.Added != 1 || len(items2) != 1 {
		t.Fatalf("unexpected xhs summary=%+v", sum2)
	}
	xhsID := items2[0].ID
	if items2[0].Platform != netutil.PlatformXiaohongshu {
		t.Fatalf("platform = %q, want xiaohongshu", items2[0].Platform)
	}
	if !strings.Contains(items2[0].Title, "十分钟低卡减脂晚餐食谱") {
		t.Fatalf("xhs title = %q", items2[0].Title)
	}

	// Mark Xiaohongshu item as read, then re-paste with different tracking params and a non-empty extraNote.
	if err := svc.MarkStatus(xhsID, StatusRead); err != nil {
		t.Fatalf("MarkStatus read: %v", err)
	}
	sum3, items3, err := svc.AddFromText(
		"https://www.xiaohongshu.com/explore/66a1b2c3?utm_medium=share",
		"周五下班买菜试做",
		false,
	)
	if err != nil {
		t.Fatalf("re-add xhs: %v", err)
	}
	if sum3.Added != 0 || sum3.Updated != 1 || len(items3) != 1 {
		t.Fatalf("expected Updated=1, got %+v", sum3)
	}
	if items3[0].Status != StatusRead {
		t.Fatalf("status reset to %q; must preserve 'read'", items3[0].Status)
	}
	if items3[0].Note != "周五下班买菜试做" {
		t.Fatalf("expected empty note to be supplemented, got %q", items3[0].Note)
	}

	// Re-pasting a third time with another note must NOT overwrite the existing non-empty note.
	sum4, items4, err := svc.AddFromText(
		"https://www.xiaohongshu.com/explore/66a1b2c3",
		"不应覆盖原有备注",
		false,
	)
	if err != nil {
		t.Fatalf("third add xhs: %v", err)
	}
	if sum4.Added != 0 || sum4.Updated != 0 || sum4.Skipped != 1 {
		t.Fatalf("expected Skipped=1, got %+v", sum4)
	}
	if items4[0].Note != "周五下班买菜试做" {
		t.Fatalf("existing note was overwritten: %q", items4[0].Note)
	}

	// Pinyin search verification ("jz" -> 减脂, "xhs" -> 小红书).
	res, err := svc.List(ListFilter{Query: "jz"})
	if err != nil {
		t.Fatalf("List query jz: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].ID != xhsID {
		t.Fatalf("pinyin search 'jz' failed: %+v", res.Items)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSSRF302LoopbackRedirectBlockedAndGracefulFallback(t *testing.T) {
	var loopbackHit atomic.Int32
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopbackHit.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<title>INTERNAL_SECRET_TITLE</title>`))
	}))
	defer internalSrv.Close()

	// Simulate a public Zhihu URL returning a 302 redirect to 127.0.0.1 internal server.
	redirectClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "zhuanlan.zhihu.com" {
				header := make(http.Header)
				header.Set("Location", internalSrv.URL+"/secret")
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     header,
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
			return http.DefaultTransport.RoundTrip(req)
		}),
	}

	st := openTestStore(t)
	svc := New(st, nil, Options{
		HTTPClient: redirectClient,
	})

	sum, items, err := svc.AddFromText("https://zhuanlan.zhihu.com/p/987654321", "防SSRF测试", false)
	if err != nil {
		t.Fatalf("AddFromText should fall back gracefully when SSRF redirect is blocked: %v", err)
	}
	if loopbackHit.Load() != 0 {
		t.Fatalf("SSRF breach: loopback target was hit %d times!", loopbackHit.Load())
	}
	if sum.Added != 1 || len(items) != 1 {
		t.Fatalf("expected item saved with fallback title, got %+v", sum)
	}
	if strings.Contains(items[0].Title, "INTERNAL_SECRET") {
		t.Fatalf("leaked internal title: %q", items[0].Title)
	}
	if items[0].Title != "zhuanlan.zhihu.com/p/987654321" {
		t.Fatalf("unexpected fallback title: %q", items[0].Title)
	}

	// Also verify default production client (HTTPClient == nil) blocks direct loopback URLs and sanitizes private og:image.
	svcDefault := New(st, nil, Options{})
	_, itemsLoop, err := svcDefault.AddFromText(internalSrv.URL+"/direct", "", true)
	if err != nil {
		t.Fatalf("AddFromText direct loopback should degrade gracefully without dialing: %v", err)
	}
	if loopbackHit.Load() != 0 {
		t.Fatalf("default client dialed loopback: hits=%d", loopbackHit.Load())
	}
	if len(itemsLoop) != 1 || strings.Contains(itemsLoop[0].Title, "INTERNAL_SECRET") {
		t.Fatalf("unexpected loopback item: %+v", itemsLoop)
	}

	// Verify valid remote HTML og:title extraction + private og:image sanitization.
	htmlClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `<!doctype html><html><head>
				<meta property="og:title" content="  知乎深度好文：SQLite WAL 调优  ">
				<meta property="og:image" content="http://127.0.0.1:9999/probe.png">
				<meta name="author" content="数据库老兵">
				<title>备用标题</title>
			</head><body>正文</body></html>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}),
	}
	svcHTML := New(st, nil, Options{HTTPClient: htmlClient})
	_, metaItems, err := svcHTML.AddFromText("https://zhuanlan.zhihu.com/p/11223344", "", false)
	if err != nil {
		t.Fatalf("AddFromText valid HTML: %v", err)
	}
	if metaItems[0].Title != "知乎深度好文：SQLite WAL 调优" {
		t.Fatalf("og:title mismatch: %q", metaItems[0].Title)
	}
	if metaItems[0].Author != "数据库老兵" {
		t.Fatalf("author mismatch: %q", metaItems[0].Author)
	}
	if metaItems[0].CoverURL != "" {
		t.Fatalf("private og:image must be stripped, got %q", metaItems[0].CoverURL)
	}
}

func TestImportBookmarks500SingleTxAndIdempotency(t *testing.T) {
	st := openTestStore(t)
	clock := newFakeClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	svc := New(st, nil, Options{
		SkipRemoteFetch: true,
		Now:             clock.Now,
	})

	var sb strings.Builder
	sb.WriteString("<!DOCTYPE NETSCAPE-Bookmark-file-1>\n<DL><p>\n")
	for i := 0; i < 500; i++ {
		var u string
		switch i % 3 {
		case 0:
			u = fmt.Sprintf("https://zhuanlan.zhihu.com/p/%d?utm_source=chrome", 100000+i)
		case 1:
			u = fmt.Sprintf("https://www.xiaohongshu.com/explore/note%04d?xhsshare=Web", i)
		default:
			u = fmt.Sprintf("https://www.douyin.com/video/%d?vd_source=bookmark", 700000+i)
		}
		sb.WriteString(fmt.Sprintf("  <DT><A HREF=%q>精选收藏条目 #%03d</A>\n", u, i))
	}
	// Add 3 non-CN links and 1 javascript: pseudo-link that should be skipped when allowOther=false.
	sb.WriteString(`  <DT><A HREF="https://news.ycombinator.com/item?id=1">HN 1</A>` + "\n")
	sb.WriteString(`  <DT><A HREF="https://github.com/golang/go">Go Repo</A>` + "\n")
	sb.WriteString(`  <DT><A HREF="https://example.org/post">Example</A>` + "\n")
	sb.WriteString(`  <DT><A HREF="javascript:alert(1)">Bad</A>` + "\n")
	sb.WriteString("</DL><p>\n")

	bmFile := filepath.Join(t.TempDir(), "bookmarks.html")
	if err := os.WriteFile(bmFile, []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write bookmarks.html: %v", err)
	}

	genBefore := st.CommitGen()
	sum1, err := svc.ImportBookmarksFile(bmFile, false)
	if err != nil {
		t.Fatalf("ImportBookmarksFile: %v", err)
	}
	genAfter := st.CommitGen()

	if sum1.Added != 500 || sum1.Updated != 0 || sum1.Skipped != 4 {
		t.Fatalf("first import summary = %+v, want Added=500 Updated=0 Skipped=4", sum1)
	}
	// Verify all 500 bookmarks were committed inside a single store.WithTx transaction (+2 generation step).
	if genAfter-genBefore != 2 {
		t.Fatalf("expected single WithTx (+2 generation step), got %d -> %d", genBefore, genAfter)
	}

	// Second import of identical file must be 100% idempotent (0 added, 504 skipped).
	sum2, err := svc.ImportBookmarksHTML(sb.String(), false)
	if err != nil {
		t.Fatalf("second ImportBookmarksHTML: %v", err)
	}
	if sum2.Added != 0 || sum2.Updated != 0 || sum2.Skipped != 504 {
		t.Fatalf("second import summary = %+v, want Added=0 Skipped=504", sum2)
	}

	// Third import with allowOther=true imports only the 3 valid external links.
	sum3, err := svc.ImportBookmarksHTML(sb.String(), true)
	if err != nil {
		t.Fatalf("third ImportBookmarksHTML allowOther=true: %v", err)
	}
	if sum3.Added != 3 || sum3.Skipped != 501 {
		t.Fatalf("third import summary = %+v, want Added=3 Skipped=501", sum3)
	}

	listRes, err := svc.List(ListFilter{})
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(listRes.Items) != 503 || listRes.UnreadCount != 503 || listRes.DustyCount != 0 {
		t.Fatalf("unexpected totals: len=%d unread=%d dusty=%d", len(listRes.Items), listRes.UnreadCount, listRes.DustyCount)
	}
}

func TestStrictSevenDayDustyThresholdUndoAndTodoConvert(t *testing.T) {
	st := openTestStore(t)
	t0 := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
	clock := newFakeClock(t0)
	todos := &mockTodoBridge{}

	svc := New(st, todos, Options{
		SkipRemoteFetch: true,
		Now:             clock.Now,
	})

	_, items, err := svc.AddFromText("https://zhuanlan.zhihu.com/p/55667788 架构整洁之道读书笔记", "精读第三章", false)
	if err != nil {
		t.Fatalf("AddFromText: %v", err)
	}
	favID := items[0].ID

	// 1 second after collecting: MUST NOT be dusty (R-18 regression defense!).
	clock.Advance(1 * time.Second)
	res1s, err := svc.List(ListFilter{})
	if err != nil {
		t.Fatalf("List at +1s: %v", err)
	}
	if len(res1s.Items) != 1 || res1s.Items[0].IsDusty || res1s.Items[0].DaysIdle != 0 || res1s.DustyCount != 0 {
		t.Fatalf("at +1s item must NOT be dusty: %+v, dustyCount=%d", res1s.Items[0], res1s.DustyCount)
	}

	// At 6 days 23 hours 59 minutes: still under 7 full days -> IsDusty == false!
	clock.Advance(6*24*time.Hour + 23*time.Hour + 58*time.Minute)
	res6d, err := svc.List(ListFilter{})
	if err != nil {
		t.Fatalf("List at 6d23h59m: %v", err)
	}
	if res6d.Items[0].IsDusty || res6d.Items[0].DaysIdle != 6 || res6d.DustyCount != 0 {
		t.Fatalf("at 6d23h59m item must NOT be dusty: %+v", res6d.Items[0])
	}

	// Advance to full 8 days unread -> IsDusty == true, DaysIdle == 8!
	clock.Advance(25 * time.Hour)
	res8d, err := svc.List(ListFilter{Status: FilterStatusDusty})
	if err != nil {
		t.Fatalf("List dusty at +8d: %v", err)
	}
	if len(res8d.Items) != 1 || !res8d.Items[0].IsDusty || res8d.Items[0].DaysIdle != 8 || res8d.DustyCount != 1 {
		t.Fatalf("at +8d unread item MUST be dusty: items=%+v dustyCount=%d", res8d.Items, res8d.DustyCount)
	}

	// Delete & 7-second Undo Restore must preserve ID, CollectedAt (still 8 days dusty!), and Note.
	deleted, err := svc.Delete(favID)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	afterDel, err := svc.List(ListFilter{})
	if err != nil || len(afterDel.Items) != 0 {
		t.Fatalf("expected empty list after delete, got len=%d err=%v", len(afterDel.Items), err)
	}
	if err := svc.Restore(deleted); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, ok, err := svc.Get(favID)
	if err != nil || !ok {
		t.Fatalf("Get after Restore: ok=%v err=%v", ok, err)
	}
	if restored.Note != "精读第三章" || !restored.IsDusty || restored.DaysIdle != 8 {
		t.Fatalf("Restore lost state: %+v", restored)
	}

	// ConvertToTodo verification.
	todoID, err := svc.ConvertToTodo(favID)
	if err != nil {
		t.Fatalf("ConvertToTodo: %v", err)
	}
	if todoID != "todo_1" || len(todos.calls) != 1 {
		t.Fatalf("unexpected todo calls: id=%q calls=%+v", todoID, todos.calls)
	}
	call := todos.calls[0]
	if call.sourceType != "favorite" || call.sourceRef != favID || call.note != "精读第三章" || call.targetURL != "https://zhuanlan.zhihu.com/p/55667788" {
		t.Fatalf("unexpected CreateTodoWithURL args: %+v", call)
	}

	// Open via headless osopen runner must open URL and mark item "read", clearing IsDusty.
	var opened []string
	restoreRunner := osopen.SetRunner(func(spec osopen.CommandSpec) error {
		opened = append(opened, strings.Join(spec.Args, " "))
		return nil
	})
	defer restoreRunner()

	if err := svc.Open(favID); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(opened) != 1 || !strings.Contains(opened[0], "https://zhuanlan.zhihu.com/p/55667788") {
		t.Fatalf("expected osopen runner to receive URL, got %+v", opened)
	}

	afterOpen, ok, err := svc.Get(favID)
	if err != nil || !ok {
		t.Fatalf("Get after Open: ok=%v err=%v", ok, err)
	}
	if afterOpen.Status != StatusRead || afterOpen.IsDusty {
		t.Fatalf("expected Status=read and IsDusty=false after Open, got %+v", afterOpen)
	}
}
