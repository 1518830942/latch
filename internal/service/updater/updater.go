package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/osopen"
	"github.com/egoist/mygo"
)

const (
	DefaultVersion    = "1.1.2"
	DefaultGitHubRepo = "1518830942/mybox-app"

	PhaseIdle        = "idle"
	PhaseChecking    = "checking"
	PhaseUpToDate    = "up_to_date"
	PhaseAvailable   = "available"
	PhaseDownloading = "downloading"
	PhaseReady       = "ready"
	PhaseError       = "error"

	githubCheckTimeout = 12 * time.Second
	maxGitHubBodyBytes = 2 << 20 // 2 MiB upper bound for release metadata JSON
)

// State represents an immutable snapshot of the application updater lifecycle.
type State struct {
	Phase           string  `json:"phase"`
	CurrentVersion  string  `json:"currentVersion"`
	LatestVersion   string  `json:"latestVersion"`
	ReleaseNotes    string  `json:"releaseNotes"`
	ReleaseURL      string  `json:"releaseURL"`
	DownloadedBytes int64   `json:"downloadedBytes"`
	TotalBytes      int64   `json:"totalBytes"`
	ProgressPercent float64 `json:"progressPercent"`
	CanInAppInstall bool    `json:"canInAppInstall"`
	RolledBackFrom  string  `json:"rolledBackFrom"`
	Error           string  `json:"error"`
	CheckedAt       int64   `json:"checkedAt"`
}

// ReleaseInfo describes an available update discovered by Backend.Check.
type ReleaseInfo struct {
	Version string
	Notes   string
	URL     string
	Install func(ctx context.Context, progress func(downloaded, total int64)) error
}

// Backend abstracts the underlying self-update engine (defaulting to mygo.Updater).
type Backend interface {
	Enabled() bool
	Check(ctx context.Context) (*ReleaseInfo, error)
	ConfirmStart()
	RolledBack() string
	Relaunch() error
}

type mygoBackend struct{}

// NewMyGoBackend binds mygo.Updater to netutil.StreamClient() (Timeout: 0 + OS system proxy)
// so double-clicked .app bundles resolve system proxies and large delta archives never hit short timeouts.
func NewMyGoBackend() Backend {
	mygo.Updater.SetHTTPClient(netutil.StreamClient())
	return mygoBackend{}
}

func (mygoBackend) Enabled() bool {
	return mygo.Updater.Enabled()
}

func (mygoBackend) Check(ctx context.Context) (*ReleaseInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	up, err := mygo.Updater.Check(ctx)
	if err != nil {
		return nil, err
	}
	if up == nil {
		return nil, nil
	}
	return &ReleaseInfo{
		Version: up.Version,
		Notes:   up.Notes,
		Install: up.Install,
	}, nil
}

func (mygoBackend) ConfirmStart() {
	mygo.Updater.ConfirmStart()
}

func (mygoBackend) RolledBack() string {
	return mygo.Updater.RolledBack()
}

func (mygoBackend) Relaunch() error {
	if !mygo.App.IsReady() {
		return errors.New("桌面运行环境尚未就绪，请手动重启应用以完成更新")
	}
	mygo.App.Relaunch()
	return nil
}

// Options configures a Service instance. Zero values use production defaults.
type Options struct {
	CurrentVersion string
	GitHubRepo     string
	APIURL         string
	HTTPClient     *http.Client
	OpenURLFunc    func(rawURL string) error
	Backend        Backend
}

type subscriber struct {
	id uint64
	fn func(State)
}

// Service manages update checking, streaming download progress, portable browser fallback,
// and startup rollback confirmation.
type Service struct {
	currentVersion string
	repo           string
	apiURL         string
	httpClient     *http.Client
	openURL        func(rawURL string) error
	backend        Backend

	statePtr atomic.Pointer[State]

	mu      sync.Mutex
	state   State
	pending *ReleaseInfo
	nextID  uint64
	subs    []subscriber
}

// New constructs an updater Service with OS-proxy-aware HTTP transport and safe defaults.
func New(opts Options) *Service {
	ver := strings.TrimSpace(opts.CurrentVersion)
	if ver == "" {
		ver = strings.TrimSpace(mygo.App.Version())
	}
	if ver == "" {
		ver = DefaultVersion
	}
	ver = stripVersionPrefix(ver)
	if ver == "" {
		ver = DefaultVersion
	}

	repo := strings.Trim(strings.TrimSpace(opts.GitHubRepo), "/")
	if repo == "" || strings.Count(repo, "/") != 1 {
		repo = DefaultGitHubRepo
	}

	backend := opts.Backend
	if backend == nil {
		backend = NewMyGoBackend()
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = netutil.ProxyClient(githubCheckTimeout)
	}

	openFn := opts.OpenURLFunc
	if openFn == nil {
		openFn = osopen.OpenURL
	}

	initState := State{
		Phase:           PhaseIdle,
		CurrentVersion:  ver,
		ReleaseURL:      defaultReleasePageURL(repo),
		CanInAppInstall: backend.Enabled(),
		RolledBackFrom:  strings.TrimSpace(backend.RolledBack()),
	}

	s := &Service{
		currentVersion: ver,
		repo:           repo,
		apiURL:         strings.TrimSpace(opts.APIURL),
		httpClient:     httpClient,
		openURL:        openFn,
		backend:        backend,
		state:          initState,
	}
	snap := initState
	s.statePtr.Store(&snap)
	return s
}

// State returns the latest updater State in O(1) without acquiring locks.
func (s *Service) State() State {
	if s == nil {
		return State{
			Phase:          PhaseIdle,
			CurrentVersion: DefaultVersion,
		}
	}
	if p := s.statePtr.Load(); p != nil {
		return *p
	}
	return State{
		Phase:          PhaseIdle,
		CurrentVersion: s.currentVersion,
	}
}

// OnChange subscribes fn to state transitions and returns an unsubscribe function.
func (s *Service) OnChange(fn func(State)) func() {
	if s == nil || fn == nil {
		return func() {}
	}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.subs = append(s.subs, subscriber{id: id, fn: fn})
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		for i := range s.subs {
			if s.subs[i].id == id {
				s.subs = append(s.subs[:i], s.subs[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}
}

func (s *Service) publishLocked() (State, []func(State)) {
	snap := s.state
	s.statePtr.Store(&snap)
	if len(s.subs) == 0 {
		return snap, nil
	}
	fns := make([]func(State), len(s.subs))
	for i := range s.subs {
		fns[i] = s.subs[i].fn
	}
	return snap, fns
}

func dispatch(snap State, fns []func(State)) {
	for _, fn := range fns {
		if fn != nil {
			fn(snap)
		}
	}
}

// ConfirmStart marks the newly launched build healthy and records any automatic rollback version.
func (s *Service) ConfirmStart() {
	if s == nil {
		return
	}
	s.backend.ConfirmStart()
	rb := strings.TrimSpace(s.backend.RolledBack())
	if rb == "" {
		return
	}

	s.mu.Lock()
	if s.state.RolledBackFrom == rb {
		s.mu.Unlock()
		return
	}
	s.state.RolledBackFrom = rb
	snap, fns := s.publishLocked()
	s.mu.Unlock()

	dispatch(snap, fns)
}

// Check inspects either the signed MyGo update feed (when packaged/enabled) or falls back
// to the GitHub Releases API (for portable .zip or local dev builds).
// Concurrent Check calls during PhaseChecking, PhaseDownloading, or PhaseReady are safely ignored.
func (s *Service) Check(ctx context.Context) (State, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	switch s.state.Phase {
	case PhaseChecking, PhaseDownloading, PhaseReady:
		cur := s.state
		s.mu.Unlock()
		return cur, nil
	}
	enabled := s.backend.Enabled()
	s.state.Phase = PhaseChecking
	s.state.CanInAppInstall = enabled
	s.state.Error = ""
	checkingSnap, checkingFns := s.publishLocked()
	s.mu.Unlock()

	dispatch(checkingSnap, checkingFns)

	if enabled {
		rel, err := s.backend.Check(ctx)
		if err != nil && errors.Is(err, mygo.ErrUpdatesDisabled) {
			return s.checkPortableGitHub(ctx)
		}
		return s.finishBackendCheck(rel, err)
	}
	return s.checkPortableGitHub(ctx)
}

func (s *Service) finishBackendCheck(rel *ReleaseInfo, checkErr error) (State, error) {
	now := time.Now().UnixMilli()

	s.mu.Lock()
	if s.state.Phase == PhaseDownloading || s.state.Phase == PhaseReady {
		cur := s.state
		s.mu.Unlock()
		return cur, nil
	}

	s.state.CheckedAt = now
	if checkErr != nil {
		s.pending = nil
		s.state.Phase = PhaseError
		s.state.Error = formatUpdaterError(checkErr)
		snap, fns := s.publishLocked()
		s.mu.Unlock()
		dispatch(snap, fns)
		return snap, checkErr
	}

	if rel == nil || strings.TrimSpace(rel.Version) == "" || CompareSemVer(rel.Version, s.currentVersion) <= 0 {
		s.pending = nil
		s.state.Phase = PhaseUpToDate
		s.state.LatestVersion = s.currentVersion
		s.state.DownloadedBytes = 0
		s.state.TotalBytes = 0
		s.state.ProgressPercent = 0
		s.state.CanInAppInstall = true
		s.state.Error = ""
		snap, fns := s.publishLocked()
		s.mu.Unlock()
		dispatch(snap, fns)
		return snap, nil
	}

	cleanVer := stripVersionPrefix(rel.Version)
	relURL := strings.TrimSpace(rel.URL)
	if !netutil.IsValidHTTPURL(relURL) {
		relURL = releaseTagURL(s.repo, rel.Version)
	}

	s.pending = rel
	s.state.Phase = PhaseAvailable
	s.state.LatestVersion = cleanVer
	s.state.ReleaseNotes = strings.TrimSpace(rel.Notes)
	s.state.ReleaseURL = relURL
	s.state.DownloadedBytes = 0
	s.state.TotalBytes = 0
	s.state.ProgressPercent = 0
	s.state.CanInAppInstall = rel.Install != nil
	s.state.Error = ""
	snap, fns := s.publishLocked()
	s.mu.Unlock()

	dispatch(snap, fns)
	return snap, nil
}

type githubReleasePayload struct {
	TagName string `json:"tag_name"`
	Name    string `json:"name"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Draft   bool   `json:"draft"`
}

func (s *Service) checkPortableGitHub(ctx context.Context) (State, error) {
	endpoint := s.apiURL
	if endpoint == "" {
		endpoint = "https://api.github.com/repos/" + s.repo + "/releases/latest"
	}

	parsedURL, parseErr := url.Parse(endpoint)
	if parseErr != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || strings.TrimSpace(parsedURL.Hostname()) == "" {
		err := errors.New("更新服务地址无效：主机名不能为空")
		return s.failCheck(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return s.failCheck(err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return s.failCheck(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return s.failCheck(fmt.Errorf("查询最新发布版本失败（HTTP %d）", resp.StatusCode))
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubBodyBytes))
	if err != nil {
		return s.failCheck(err)
	}

	var payload githubReleasePayload
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		return s.failCheck(errors.New("解析发布版本信息失败"))
	}

	tag := strings.TrimSpace(payload.TagName)
	if tag == "" || payload.Draft {
		return s.failCheck(errors.New("未获取到有效的正式版本标签"))
	}

	relURL := strings.TrimSpace(payload.HTMLURL)
	if !netutil.IsValidHTTPURL(relURL) {
		relURL = releaseTagURL(s.repo, tag)
	}

	now := time.Now().UnixMilli()
	s.mu.Lock()
	if s.state.Phase == PhaseDownloading || s.state.Phase == PhaseReady {
		cur := s.state
		s.mu.Unlock()
		return cur, nil
	}

	s.pending = nil
	s.state.CheckedAt = now
	s.state.CanInAppInstall = false
	s.state.DownloadedBytes = 0
	s.state.TotalBytes = 0
	s.state.ProgressPercent = 0
	s.state.Error = ""

	if CompareSemVer(tag, s.currentVersion) > 0 {
		s.state.Phase = PhaseAvailable
		s.state.LatestVersion = stripVersionPrefix(tag)
		s.state.ReleaseNotes = strings.TrimSpace(payload.Body)
		s.state.ReleaseURL = relURL
	} else {
		s.state.Phase = PhaseUpToDate
		s.state.LatestVersion = s.currentVersion
		s.state.ReleaseURL = relURL
	}

	snap, fns := s.publishLocked()
	s.mu.Unlock()

	dispatch(snap, fns)
	return snap, nil
}

func (s *Service) failCheck(err error) (State, error) {
	now := time.Now().UnixMilli()

	s.mu.Lock()
	if s.state.Phase == PhaseDownloading || s.state.Phase == PhaseReady {
		cur := s.state
		s.mu.Unlock()
		return cur, nil
	}
	s.pending = nil
	s.state.Phase = PhaseError
	s.state.CheckedAt = now
	s.state.Error = formatUpdaterError(err)
	snap, fns := s.publishLocked()
	s.mu.Unlock()

	dispatch(snap, fns)
	return snap, err
}

// Install downloads and verifies the pending update package when in-app updates are enabled.
// Duplicate concurrent calls while PhaseDownloading or PhaseReady return immediately without clobbering state.
func (s *Service) Install(ctx context.Context) (State, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	switch s.state.Phase {
	case PhaseDownloading, PhaseReady:
		cur := s.state
		s.mu.Unlock()
		return cur, nil
	case PhaseChecking:
		cur := s.state
		s.mu.Unlock()
		return cur, errors.New("正在检查更新，请稍候再试")
	}

	if !s.backend.Enabled() || !s.state.CanInAppInstall {
		cur := s.state
		s.mu.Unlock()
		return cur, errors.New("当前便携版不支持应用内覆盖安装，请前往发布页下载更新")
	}
	if s.pending == nil || s.pending.Install == nil {
		cur := s.state
		s.mu.Unlock()
		return cur, errors.New("尚未发现可安装的新版本，请先检查更新")
	}

	pending := s.pending
	s.state.Phase = PhaseDownloading
	s.state.DownloadedBytes = 0
	s.state.TotalBytes = 0
	s.state.ProgressPercent = 0
	s.state.Error = ""
	startSnap, startFns := s.publishLocked()
	s.mu.Unlock()

	dispatch(startSnap, startFns)

	err := pending.Install(ctx, func(downloaded, total int64) {
		if downloaded < 0 {
			downloaded = 0
		}
		if total < 0 {
			total = 0
		}
		var pct float64
		if total > 0 {
			pct = (float64(downloaded) * 100.0) / float64(total)
			if pct < 0 {
				pct = 0
			} else if pct > 100 {
				pct = 100
			}
		}

		s.mu.Lock()
		if s.state.Phase != PhaseDownloading {
			s.mu.Unlock()
			return
		}
		s.state.DownloadedBytes = downloaded
		s.state.TotalBytes = total
		s.state.ProgressPercent = pct
		pSnap, pFns := s.publishLocked()
		s.mu.Unlock()

		dispatch(pSnap, pFns)
	})

	s.mu.Lock()
	if err != nil {
		s.state.Phase = PhaseError
		s.state.Error = formatUpdaterError(err)
		errSnap, errFns := s.publishLocked()
		s.mu.Unlock()
		dispatch(errSnap, errFns)
		return errSnap, err
	}

	if s.state.TotalBytes > 0 && s.state.DownloadedBytes < s.state.TotalBytes {
		s.state.DownloadedBytes = s.state.TotalBytes
	}
	s.state.ProgressPercent = 100
	s.state.Phase = PhaseReady
	s.state.Error = ""
	readySnap, readyFns := s.publishLocked()
	s.mu.Unlock()

	dispatch(readySnap, readyFns)
	return readySnap, nil
}

// InstallOrOpenRelease triggers in-app installation when supported, or safely opens
// the verified GitHub Release page in the system default browser for portable/dev builds.
func (s *Service) InstallOrOpenRelease(ctx context.Context) (State, error) {
	cur := s.State()
	if s.backend.Enabled() && cur.CanInAppInstall {
		return s.Install(ctx)
	}
	err := s.OpenReleasePage()
	return s.State(), err
}

// OpenReleasePage opens the active release URL (falling back to the repository releases page)
// in the user's default browser via osopen.OpenURL.
func (s *Service) OpenReleasePage() error {
	target := strings.TrimSpace(s.State().ReleaseURL)
	if !netutil.IsValidHTTPURL(target) {
		target = defaultReleasePageURL(s.repo)
	}
	u, err := url.Parse(target)
	if err != nil || strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("发布页链接无效")
	}
	return s.openURL(target)
}

// ApplyAndRelaunch restarts the application after an update reaches PhaseReady.
func (s *Service) ApplyAndRelaunch() error {
	s.mu.Lock()
	phase := s.state.Phase
	s.mu.Unlock()

	if phase != PhaseReady {
		return errors.New("更新包尚未下载校验完成，无法立即重启更新")
	}
	return s.backend.Relaunch()
}

func defaultReleasePageURL(repo string) string {
	return "https://github.com/" + repo + "/releases/latest"
}

func releaseTagURL(repo, rawVersion string) string {
	v := stripVersionPrefix(rawVersion)
	if v == "" {
		return defaultReleasePageURL(repo)
	}
	return "https://github.com/" + repo + "/releases/tag/v" + url.PathEscape(v)
}

func stripVersionPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > 1 && (s[0] == 'v' || s[0] == 'V') {
		return strings.TrimSpace(s[1:])
	}
	return s
}

func formatUpdaterError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "更新操作已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "连接更新服务超时，请检查网络或系统代理设置"
	}
	return err.Error()
}

type parsedSemVer struct {
	core       []string
	prerelease []string
	hasPre     bool
	valid      bool
}

// CompareSemVer compares version strings a and b according to SemVer 2.0 precedence rules.
// It strips optional leading 'v'/'V', ignores '+build' metadata, compares arbitrarily large
// numeric segments as digit strings without uint64 overflow, and ranks '-prerelease' below
// the corresponding final release without locking out pre-release upgrade chains.
func CompareSemVer(a, b string) int {
	pa := parseSemVer(a)
	pb := parseSemVer(b)

	if !pa.valid && !pb.valid {
		return 0
	}
	if !pa.valid {
		return -1
	}
	if !pb.valid {
		return 1
	}

	maxCore := max(len(pa.core), len(pb.core))
	if maxCore < 3 {
		maxCore = 3
	}
	for i := 0; i < maxCore; i++ {
		sa := "0"
		if i < len(pa.core) && pa.core[i] != "" {
			sa = pa.core[i]
		}
		sb := "0"
		if i < len(pb.core) && pb.core[i] != "" {
			sb = pb.core[i]
		}
		if c := compareSemVerIdent(sa, sb); c != 0 {
			return c
		}
	}

	// Normal release has higher precedence than a pre-release of the same core version.
	if !pa.hasPre && !pb.hasPre {
		return 0
	}
	if pa.hasPre && !pb.hasPre {
		return -1
	}
	if !pa.hasPre && pb.hasPre {
		return 1
	}

	// Compare pre-release dot-separated identifiers left-to-right.
	minPre := min(len(pa.prerelease), len(pb.prerelease))
	for i := 0; i < minPre; i++ {
		if c := compareSemVerIdent(pa.prerelease[i], pb.prerelease[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(pa.prerelease) < len(pb.prerelease):
		return -1
	case len(pa.prerelease) > len(pb.prerelease):
		return 1
	default:
		return 0
	}
}

func parseSemVer(raw string) parsedSemVer {
	s := stripVersionPrefix(raw)
	if s == "" {
		return parsedSemVer{}
	}

	// Strip SemVer 2.0 build metadata (+...).
	if plusIdx := strings.IndexByte(s, '+'); plusIdx >= 0 {
		s = s[:plusIdx]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return parsedSemVer{}
	}

	corePart := s
	var prePart string
	hasPre := false
	if dashIdx := strings.IndexByte(s, '-'); dashIdx >= 0 {
		corePart = s[:dashIdx]
		prePart = s[dashIdx+1:]
		hasPre = true
	}

	if corePart == "" {
		return parsedSemVer{}
	}

	coreSegs := strings.Split(corePart, ".")
	var preSegs []string
	if hasPre {
		if prePart == "" {
			preSegs = []string{""}
		} else {
			preSegs = strings.Split(prePart, ".")
		}
	}

	return parsedSemVer{
		core:       coreSegs,
		prerelease: preSegs,
		hasPre:     hasPre,
		valid:      true,
	}
}

// compareSemVerIdent compares two SemVer identifiers without integer overflow:
//   - Two pure-digit identifiers are compared numerically by normalized length then ASCII digits.
//   - Pure-digit identifiers always have lower precedence than alphanumeric identifiers (SemVer 2.0 §11.4.3).
//   - Two alphanumeric identifiers are compared in ASCII lexical order.
func compareSemVerIdent(a, b string) int {
	aNum := isAllDigits(a)
	bNum := isAllDigits(b)

	if aNum && bNum {
		na := trimLeadingZeros(a)
		nb := trimLeadingZeros(b)
		if len(na) < len(nb) {
			return -1
		}
		if len(na) > len(nb) {
			return 1
		}
		return strings.Compare(na, nb)
	}

	if aNum && !bNum {
		return -1
	}
	if !aNum && bNum {
		return 1
	}
	return strings.Compare(a, b)
}

func isAllDigits(s string) bool {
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

func trimLeadingZeros(digits string) string {
	i := 0
	for i < len(digits)-1 && digits[i] == '0' {
		i++
	}
	return digits[i:]
}
