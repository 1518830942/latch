package updater

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/1518830942/latch/internal/netutil"
)

func TestCompareSemVer(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"v1.2.0", "1.2.0", 0},
		{"V1.2.0", "v1.2.0", 0},
		{"1.2", "1.2.0", 0},
		{"01.02.003", "1.2.3", 0},
		{"1.0.0+20261220", "1.0.0+exp.sha.5114f85", 0},
		{"1.0.1", "1.0.0", 1},
		{"1.10.0", "1.2.0", 1},
		{"2.0.0", "1.99.99", 1},
		// Pre-release vs normal release & pre-release upgrade chain (not locked out!)
		{"1.0.0-beta.1", "1.0.0", -1},
		{"1.0.0", "1.0.0-beta.1", 1},
		{"1.0.0-beta.14", "1.0.0-beta.13", 1},
		{"1.0.0-beta.2", "1.0.0-beta.11", -1},
		{"1.0.0-1", "1.0.0-alpha", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1},
		{"1.0.0-alpha.beta", "1.0.0-beta", -1},
		{"1.0.0-beta", "1.0.0-beta.2", -1},
		{"1.0.0-beta.11", "1.0.0-rc.1", -1},
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.1.0-beta.1", "1.0.9", 1},
		// Huge numbers far exceeding uint64 / 128-bit limits (zero integer overflow!)
		{
			"1.0.999999999999999999999999999999999999999999",
			"1.0.1000000000000000000000000000000000000000000",
			-1,
		},
		{
			"V99999999999999999999999999999999.0.0",
			"v99999999999999999999999999999998.999.999",
			1,
		},
		{
			"1.0.0-beta.9999999999999999999999999999999999",
			"1.0.0-beta.10000000000000000000000000000000000",
			-1,
		},
		// Empty / invalid handling
		{"", "", 0},
		{"", "1.0.0", -1},
		{"1.0.0", "", 1},
	}

	for _, tc := range cases {
		if got := CompareSemVer(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareSemVer(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
		if rev := CompareSemVer(tc.b, tc.a); rev != -tc.want {
			t.Errorf("CompareSemVer(%q, %q) = %d, want %d", tc.b, tc.a, rev, -tc.want)
		}
	}
}

func TestDefaultMyGoBackendInitSafeBeforeAppRun(t *testing.T) {
	svc := New(Options{CurrentVersion: "1.0.0"})
	st := svc.State()
	if st.Phase != PhaseIdle {
		t.Fatalf("expected PhaseIdle, got %q", st.Phase)
	}
	if st.CurrentVersion != "1.0.0" {
		t.Fatalf("unexpected CurrentVersion: %q", st.CurrentVersion)
	}
	// ConfirmStart before App.Run must not panic.
	svc.ConfirmStart()
}

type mockBackend struct {
	mu             sync.Mutex
	enabled        bool
	rolledBack     string
	confirmed      bool
	relaunchCalled int
	checkCalls     atomic.Int32
	checkFn        func(ctx context.Context) (*ReleaseInfo, error)
}

func (m *mockBackend) Enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled
}

func (m *mockBackend) Check(ctx context.Context) (*ReleaseInfo, error) {
	m.checkCalls.Add(1)
	if m.checkFn != nil {
		return m.checkFn(ctx)
	}
	return nil, nil
}

func (m *mockBackend) ConfirmStart() {
	m.mu.Lock()
	m.confirmed = true
	m.mu.Unlock()
}

func (m *mockBackend) RolledBack() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	rb := m.rolledBack
	m.rolledBack = "" // emulate mygo rolledBackOnce()
	return rb
}

func (m *mockBackend) Relaunch() error {
	m.mu.Lock()
	m.relaunchCalled++
	m.mu.Unlock()
	return nil
}

func TestInAppUpdateProgressConcurrencyGuardsAndRelaunch(t *testing.T) {
	var installCalls atomic.Int32
	allowFinish := make(chan struct{})
	inDownload := make(chan struct{})
	var failFirstInstall atomic.Bool
	failFirstInstall.Store(true)

	mb := &mockBackend{
		enabled:    true,
		rolledBack: "",
	}
	mb.checkFn = func(ctx context.Context) (*ReleaseInfo, error) {
		return &ReleaseInfo{
			Version: "v1.2.0",
			Notes:   "- 原生无锁搜索提速\n- 双语别名增强",
			Install: func(ctx context.Context, progress func(downloaded, total int64)) error {
				callNum := installCalls.Add(1)
				progress(0, 1000)
				progress(400, 1000)
				if callNum == 1 && failFirstInstall.Load() {
					return errors.New("模拟网络中断")
				}
				close(inDownload)
				<-allowFinish
				progress(1000, 1000)
				return nil
			},
		}, nil
	}

	svc := New(Options{
		CurrentVersion: "1.0.0",
		Backend:        mb,
	})

	// Simulate rollback detected when ConfirmStart runs.
	mb.mu.Lock()
	mb.rolledBack = "1.1.9"
	mb.mu.Unlock()

	var eventsMu sync.Mutex
	var observed []State
	unsub := svc.OnChange(func(st State) {
		eventsMu.Lock()
		observed = append(observed, st)
		eventsMu.Unlock()
	})
	defer unsub()

	svc.ConfirmStart()
	if got := svc.State().RolledBackFrom; got != "1.1.9" {
		t.Fatalf("expected RolledBackFrom=1.1.9, got %q", got)
	}
	// Second ConfirmStart must NOT erase RolledBackFrom even though rolledBackOnce returns "".
	svc.ConfirmStart()
	if got := svc.State().RolledBackFrom; got != "1.1.9" {
		t.Fatalf("RolledBackFrom was erased on second ConfirmStart: %q", got)
	}

	// Cannot ApplyAndRelaunch before PhaseReady.
	if err := svc.ApplyAndRelaunch(); err == nil {
		t.Fatalf("expected error calling ApplyAndRelaunch before PhaseReady")
	}

	// Check discovers 1.2.0.
	st, err := svc.Check(context.Background())
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if st.Phase != PhaseAvailable || st.LatestVersion != "1.2.0" || !st.CanInAppInstall {
		t.Fatalf("unexpected state after Check: %+v", st)
	}

	// First Install fails -> transitions to PhaseError, preserves pending update for retry.
	st, err = svc.Install(context.Background())
	if err == nil || st.Phase != PhaseError {
		t.Fatalf("expected PhaseError on first install failure, got st=%+v err=%v", st, err)
	}

	// Retry Install succeeds; while blocked in PhaseDownloading, concurrent Check and Install must NOT clobber!
	failFirstInstall.Store(false)
	installDone := make(chan error, 1)
	go func() {
		_, iErr := svc.InstallOrOpenRelease(context.Background())
		installDone <- iErr
	}()

	<-inDownload
	if cur := svc.State(); cur.Phase != PhaseDownloading || cur.ProgressPercent != 40 {
		t.Fatalf("expected PhaseDownloading at 40%%, got %+v", cur)
	}

	// Fire concurrent duplicate Check and Install calls while downloading.
	var dupWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		dupWG.Add(2)
		go func() {
			defer dupWG.Done()
			s, err := svc.Check(context.Background())
			if err != nil || s.Phase != PhaseDownloading {
				t.Errorf("concurrent Check clobbered PhaseDownloading: st=%+v err=%v", s, err)
			}
		}()
		go func() {
			defer dupWG.Done()
			s, err := svc.Install(context.Background())
			if err != nil || s.Phase != PhaseDownloading {
				t.Errorf("concurrent Install clobbered PhaseDownloading: st=%+v err=%v", s, err)
			}
		}()
	}
	dupWG.Wait()

	// Unblock completion -> PhaseReady.
	close(allowFinish)
	if err := <-installDone; err != nil {
		t.Fatalf("retry Install failed: %v", err)
	}

	ready := svc.State()
	if ready.Phase != PhaseReady || ready.ProgressPercent != 100 || ready.DownloadedBytes != 1000 {
		t.Fatalf("expected PhaseReady at 100%%, got %+v", ready)
	}
	if installCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 install invocations (1 failed + 1 succeeded), got %d", installCalls.Load())
	}

	// Once PhaseReady, duplicate Check or Install must still preserve PhaseReady!
	if s, err := svc.Check(context.Background()); err != nil || s.Phase != PhaseReady {
		t.Fatalf("Check overwrote PhaseReady: %+v err=%v", s, err)
	}
	if s, err := svc.Install(context.Background()); err != nil || s.Phase != PhaseReady {
		t.Fatalf("Install overwrote PhaseReady: %+v err=%v", s, err)
	}
	if mb.checkCalls.Load() != 1 {
		t.Fatalf("expected Backend.Check called once, got %d", mb.checkCalls.Load())
	}

	if err := svc.ApplyAndRelaunch(); err != nil {
		t.Fatalf("ApplyAndRelaunch failed: %v", err)
	}
	if mb.relaunchCalled != 1 {
		t.Fatalf("expected Relaunch called once, got %d", mb.relaunchCalled)
	}

	eventsMu.Lock()
	eventCount := len(observed)
	eventsMu.Unlock()
	if eventCount < 6 {
		t.Fatalf("expected rich OnChange notifications, got %d", eventCount)
	}
}

func TestPortableModeFallbackOpensBrowserReleasePage(t *testing.T) {
	var remoteTag atomic.Value
	remoteTag.Store("V1.3.0")

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := remoteTag.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"tag_name": %q,
			"name": "Latch %s",
			"body": "便携版发布说明",
			"html_url": "https://github.com/1518830942/latch/releases/tag/v1.3.0",
			"draft": false
		}`, tag, tag)
	}))
	defer srv.Close()
	srvURL = srv.URL

	mb := &mockBackend{enabled: false}
	var openedURL string
	svc := New(Options{
		CurrentVersion: "1.0.0",
		APIURL:         srvURL + "/repos/1518830942/latch/releases/latest",
		HTTPClient:     netutil.NewLoopbackTestClient(5 * time.Second),
		Backend:        mb,
		OpenURLFunc: func(rawURL string) error {
			openedURL = rawURL
			return nil
		},
	})

	st, err := svc.Check(context.Background())
	if err != nil {
		t.Fatalf("portable Check failed: %v", err)
	}
	if st.Phase != PhaseAvailable || st.CanInAppInstall || st.LatestVersion != "1.3.0" {
		t.Fatalf("unexpected portable available state: %+v", st)
	}

	// Direct in-app Install must be rejected in portable mode.
	if _, err := svc.Install(context.Background()); err == nil {
		t.Fatalf("expected direct Install to fail in portable mode")
	}

	// InstallOrOpenRelease must open browser to release page without touching local files.
	if _, err := svc.InstallOrOpenRelease(context.Background()); err != nil {
		t.Fatalf("InstallOrOpenRelease failed: %v", err)
	}
	if openedURL != "https://github.com/1518830942/latch/releases/tag/v1.3.0" {
		t.Fatalf("unexpected opened release URL: %q", openedURL)
	}

	// When remote tag is <= currentVersion, enter PhaseUpToDate.
	remoteTag.Store("v1.0.0-beta.9")
	st, err = svc.Check(context.Background())
	if err != nil {
		t.Fatalf("portable Check up-to-date failed: %v", err)
	}
	if st.Phase != PhaseUpToDate || st.CanInAppInstall {
		t.Fatalf("expected PhaseUpToDate, got %+v", st)
	}

	// Malformed API URL with empty hostname must fail cleanly into PhaseError.
	badSvc := New(Options{
		CurrentVersion: "1.0.0",
		APIURL:         "https:///repos/1518830942/latch/releases/latest",
		HTTPClient:     netutil.NewLoopbackTestClient(2 * time.Second),
		Backend:        mb,
	})
	badSt, err := badSvc.Check(context.Background())
	if err == nil || badSt.Phase != PhaseError {
		t.Fatalf("expected empty-hostname APIURL to fail into PhaseError, got st=%+v err=%v", badSt, err)
	}
}
