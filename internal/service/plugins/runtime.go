package plugins

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/1518830942/latch/internal/netutil"
	"github.com/1518830942/latch/internal/osopen"
	"github.com/1518830942/latch/internal/store"
	"github.com/dop251/goja"
)

const (
	defaultPluginCallTimeout = 5 * time.Second
	maxPluginCallStackSize   = 512
	maxPluginHTTPBodyBytes   = 4 * 1024 * 1024
	maxPluginKVKeyBytes      = 256
	maxPluginKVValBytes      = 1024 * 1024
	kvCoalesceDelay          = 20 * time.Millisecond
)

var (
	ErrPluginTimeout    = errors.New("插件执行超时已被安全中断")
	ErrPluginStopped    = errors.New("插件已停用或已卸载")
	ErrPermissionDenied = errors.New("插件权限不足")
)

type kvMutation struct {
	value   string
	deleted bool
	seq     uint64
}

type kvBucket struct {
	uninstalled bool
	data        map[string]string
	dirty       map[string]kvMutation
}

// kvEngine maintains an in-memory hot table with coalesced async SQLite writeback
// and strict lock-ordered synchronous drain (flushMu -> mu -> store.WithTx).
type kvEngine struct {
	st *store.Store

	flushMu sync.Mutex

	mu      sync.Mutex
	seq     uint64
	closed  bool
	buckets map[string]*kvBucket

	wakeCh chan struct{}
	stopCh chan struct{}
	wg     sync.WaitGroup
}

func newKVEngine(st *store.Store) (*kvEngine, error) {
	kv := &kvEngine{
		st:      st,
		buckets: make(map[string]*kvBucket),
		wakeCh:  make(chan struct{}, 1),
		stopCh:  make(chan struct{}),
	}
	if err := kv.preload(); err != nil {
		return nil, err
	}
	kv.wg.Add(1)
	go kv.loop()
	return kv, nil
}

func (kv *kvEngine) preload() error {
	if kv.st == nil {
		return nil
	}
	rows, err := kv.st.Query(`SELECT plugin_id, key, value FROM plugin_kv`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var pid, k, v string
		if err := rows.Scan(&pid, &k, &v); err != nil {
			return err
		}
		b := kv.ensureBucketLocked(pid)
		b.data[k] = v
	}
	return rows.Err()
}

func (kv *kvEngine) ensureBucketLocked(pluginID string) *kvBucket {
	b, ok := kv.buckets[pluginID]
	if !ok {
		b = &kvBucket{
			data:  make(map[string]string),
			dirty: make(map[string]kvMutation),
		}
		kv.buckets[pluginID] = b
	}
	return b
}

func (kv *kvEngine) get(pluginID, key string) (string, bool) {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	b, ok := kv.buckets[pluginID]
	if !ok || b.uninstalled {
		return "", false
	}
	val, exists := b.data[key]
	return val, exists
}

func (kv *kvEngine) set(pluginID, key, value string) error {
	if len(key) == 0 || len(key) > maxPluginKVKeyBytes {
		return errors.New("存储键长度非法")
	}
	if len(value) > maxPluginKVValBytes {
		return errors.New("存储值超过 1MB 上限")
	}

	kv.mu.Lock()
	if kv.closed {
		kv.mu.Unlock()
		return ErrPluginStopped
	}
	b := kv.ensureBucketLocked(pluginID)
	if b.uninstalled {
		kv.mu.Unlock()
		return ErrPluginStopped
	}
	kv.seq++
	b.data[key] = value
	b.dirty[key] = kvMutation{
		value:   value,
		deleted: false,
		seq:     kv.seq,
	}
	kv.mu.Unlock()

	kv.signalWake()
	return nil
}

func (kv *kvEngine) remove(pluginID, key string) error {
	if len(key) == 0 || len(key) > maxPluginKVKeyBytes {
		return nil
	}

	kv.mu.Lock()
	if kv.closed {
		kv.mu.Unlock()
		return ErrPluginStopped
	}
	b := kv.ensureBucketLocked(pluginID)
	if b.uninstalled {
		kv.mu.Unlock()
		return ErrPluginStopped
	}
	kv.seq++
	delete(b.data, key)
	b.dirty[key] = kvMutation{
		deleted: true,
		seq:     kv.seq,
	}
	kv.mu.Unlock()

	kv.signalWake()
	return nil
}

func (kv *kvEngine) signalWake() {
	select {
	case kv.wakeCh <- struct{}{}:
	default:
	}
}

func (kv *kvEngine) loop() {
	defer kv.wg.Done()

	var timer *time.Timer
	var timerCh <-chan time.Time
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timerCh = nil
		}
	}
	defer stopTimer()

	for {
		select {
		case <-kv.stopCh:
			return
		case <-kv.wakeCh:
			if timer == nil {
				timer = time.NewTimer(kvCoalesceDelay)
			} else {
				stopTimer()
				timer.Reset(kvCoalesceDelay)
			}
			timerCh = timer.C
		case <-timerCh:
			timerCh = nil
			if err := kv.flushOnce(); err != nil {
				// Transient busy or I/O error: dirty mutations remain intact; schedule retry.
				if timer == nil {
					timer = time.NewTimer(40 * time.Millisecond)
				} else {
					timer.Reset(40 * time.Millisecond)
				}
				timerCh = timer.C
			}
		}
	}
}

type pendingKVOp struct {
	pluginID string
	key      string
	mut      kvMutation
}

func (kv *kvEngine) flushOnce() error {
	if kv.st == nil {
		return nil
	}

	kv.flushMu.Lock()
	defer kv.flushMu.Unlock()

	kv.mu.Lock()
	var ops []pendingKVOp
	for pid, b := range kv.buckets {
		if b.uninstalled || len(b.dirty) == 0 {
			continue
		}
		for k, mut := range b.dirty {
			ops = append(ops, pendingKVOp{
				pluginID: pid,
				key:      k,
				mut:      mut,
			})
		}
	}
	kv.mu.Unlock()

	if len(ops) == 0 {
		return nil
	}

	nowMillis := time.Now().UnixMilli()
	err := kv.st.WithTx(func(tx *sql.Tx) error {
		upsertStmt, err := tx.Prepare(`
			INSERT INTO plugin_kv (plugin_id, key, value, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(plugin_id, key) DO UPDATE SET
				value = excluded.value,
				updated_at = excluded.updated_at
		`)
		if err != nil {
			return err
		}
		defer upsertStmt.Close()

		delStmt, err := tx.Prepare(`DELETE FROM plugin_kv WHERE plugin_id = ? AND key = ?`)
		if err != nil {
			return err
		}
		defer delStmt.Close()

		for _, op := range ops {
			if op.mut.deleted {
				if _, err := delStmt.Exec(op.pluginID, op.key); err != nil {
					return err
				}
			} else {
				if _, err := upsertStmt.Exec(op.pluginID, op.key, op.mut.value, nowMillis); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	kv.mu.Lock()
	for _, op := range ops {
		b, ok := kv.buckets[op.pluginID]
		if !ok || b.uninstalled {
			continue
		}
		if cur, exists := b.dirty[op.key]; exists && cur.seq == op.mut.seq {
			delete(b.dirty, op.key)
		}
	}
	kv.mu.Unlock()
	return nil
}

func (kv *kvEngine) hasDirty() bool {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	for _, b := range kv.buckets {
		if !b.uninstalled && len(b.dirty) > 0 {
			return true
		}
	}
	return false
}

func (kv *kvEngine) flushAllSync() error {
	var lastErr error
	for attempt := 0; attempt < 20; attempt++ {
		if !kv.hasDirty() {
			return nil
		}
		lastErr = kv.flushOnce()
		if lastErr == nil && !kv.hasDirty() {
			return nil
		}
		if lastErr != nil && !isSQLiteBusyErr(lastErr) {
			return lastErr
		}
		time.Sleep(time.Duration(5+attempt*4) * time.Millisecond)
	}
	return lastErr
}

// purgePlugin atomically tombstones pluginID under flushMu -> mu and removes all persisted KV/state rows,
// guaranteeing no concurrent async flush can ever resurrect deleted KV entries.
func (kv *kvEngine) purgePlugin(pluginID string, alsoDeleteState bool) error {
	kv.flushMu.Lock()
	defer kv.flushMu.Unlock()

	kv.mu.Lock()
	b := kv.ensureBucketLocked(pluginID)
	b.uninstalled = true
	b.data = make(map[string]string)
	b.dirty = make(map[string]kvMutation)
	kv.mu.Unlock()

	if kv.st == nil {
		return nil
	}
	return kv.st.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM plugin_kv WHERE plugin_id = ?`, pluginID); err != nil {
			return err
		}
		if alsoDeleteState {
			if _, err := tx.Exec(`DELETE FROM plugins_state WHERE plugin_id = ?`, pluginID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (kv *kvEngine) resetInstalledPlugin(pluginID string) {
	kv.flushMu.Lock()
	defer kv.flushMu.Unlock()

	kv.mu.Lock()
	b := kv.ensureBucketLocked(pluginID)
	if b.uninstalled {
		b.uninstalled = false
		b.data = make(map[string]string)
		b.dirty = make(map[string]kvMutation)
	}
	kv.mu.Unlock()
}

func (kv *kvEngine) close() error {
	kv.mu.Lock()
	alreadyClosed := kv.closed
	kv.closed = true
	kv.mu.Unlock()

	if !alreadyClosed {
		close(kv.stopCh)
	}
	kv.wg.Wait()
	return kv.flushAllSync()
}

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "sqlite_busy") ||
		strings.Contains(lower, "database is locked") ||
		strings.Contains(lower, "database table is locked")
}

type programCache struct {
	mu       sync.RWMutex
	programs map[string]*goja.Program
}

func newProgramCache() *programCache {
	return &programCache{
		programs: make(map[string]*goja.Program, 16),
	}
}

func (pc *programCache) compileFile(filePath string) (*goja.Program, error) {
	rawBytes, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("读取插件脚本失败: %w", err)
	}
	src := string(rawBytes)
	sum := sha256.Sum256(append([]byte(filePath+"\x00"), rawBytes...))
	cacheKey := hex.EncodeToString(sum[:])

	pc.mu.RLock()
	cached, ok := pc.programs[cacheKey]
	pc.mu.RUnlock()
	if ok {
		return cached, nil
	}

	prog, err := goja.Compile(filepath.Base(filePath), src, false)
	if err != nil {
		return nil, fmt.Errorf("编译插件脚本失败: %w", err)
	}

	pc.mu.Lock()
	if len(pc.programs) >= 128 {
		clear(pc.programs)
	}
	pc.programs[cacheKey] = prog
	pc.mu.Unlock()
	return prog, nil
}

type pluginRuntime struct {
	svc         *Service
	manifest    PluginManifest
	installPath string
	isBuiltin   bool
	callTimeout time.Duration

	perms        map[string]bool
	httpDomains  []string
	httpWildcard bool

	mu         sync.Mutex
	vm         *goja.Runtime
	lifeCtx    context.Context
	cancelLife context.CancelFunc
	callCtxPtr atomic.Pointer[context.Context]
	stopped    atomic.Bool

	onEnter         goja.Callable
	onInput         goja.Callable
	onSearch        goja.Callable
	onAction        goja.Callable
	onFloatingInput goja.Callable

	lastView PluginView
}

func newPluginRuntime(svc *Service, info PluginInfo, prog *goja.Program, callTimeout time.Duration) (*pluginRuntime, error) {
	if callTimeout <= 0 {
		callTimeout = defaultPluginCallTimeout
	}
	lifeCtx, cancelLife := context.WithCancel(context.Background())

	perms := make(map[string]bool, len(info.Manifest.Permissions))
	var domains []string
	wildcard := false

	for _, rawPerm := range info.Manifest.Permissions {
		p := strings.TrimSpace(rawPerm)
		if p == "" {
			continue
		}
		perms[p] = true
		if strings.HasPrefix(strings.ToLower(p), "http:") {
			dom := strings.TrimSpace(p[5:])
			if dom == "*" {
				wildcard = true
			} else if dom != "" {
				domains = append(domains, dom)
			}
		}
	}

	vm := goja.New()
	vm.SetMaxCallStackSize(maxPluginCallStackSize)

	rt := &pluginRuntime{
		svc:          svc,
		manifest:     info.Manifest,
		installPath:  info.InstallPath,
		isBuiltin:    info.IsBuiltin,
		callTimeout:  callTimeout,
		perms:        perms,
		httpDomains:  domains,
		httpWildcard: wildcard,
		vm:           vm,
		lifeCtx:      lifeCtx,
		cancelLife:   cancelLife,
		lastView: PluginView{
			PluginID: info.Manifest.ID,
			Title:    info.Manifest.Name,
		},
	}

	if err := rt.installUtoolsSandbox(); err != nil {
		cancelLife()
		return nil, err
	}

	if err := rt.runGuarded(func() error {
		_, runErr := rt.vm.RunProgram(prog)
		return runErr
	}); err != nil {
		rt.Interrupt("插件初始化失败")
		return nil, err
	}

	return rt, nil
}

func (rt *pluginRuntime) hasPerm(name string) bool {
	return rt.perms[name]
}

func (rt *pluginRuntime) canAccessHTTPDomain(host string) bool {
	if rt.httpWildcard {
		return true
	}
	for _, d := range rt.httpDomains {
		if netutil.MatchDomain(host, d) {
			return true
		}
	}
	return false
}

func (rt *pluginRuntime) Interrupt(reason string) {
	rt.stopped.Store(true)
	rt.cancelLife()
	if reason == "" {
		reason = "插件已停止"
	}
	rt.vm.Interrupt(reason)
}

func (rt *pluginRuntime) currentCallContext() context.Context {
	if ptr := rt.callCtxPtr.Load(); ptr != nil {
		return *ptr
	}
	return rt.lifeCtx
}

func (rt *pluginRuntime) runGuarded(fn func() error) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	if rt.stopped.Load() {
		return ErrPluginStopped
	}

	rt.vm.ClearInterrupt()
	callCtx, cancelCall := context.WithCancel(rt.lifeCtx)
	rt.callCtxPtr.Store(&callCtx)

	var timedOut atomic.Bool
	// time.AfterFunc uses Go's monotonic runtime timer, immune to wall-clock rollback.
	watchdog := time.AfterFunc(rt.callTimeout, func() {
		timedOut.Store(true)
		cancelCall()
		rt.vm.Interrupt("插件响应超时")
	})
	defer func() {
		watchdog.Stop()
		cancelCall()
		rt.callCtxPtr.Store(nil)
	}()

	err := fn()
	if err == nil {
		return nil
	}
	if timedOut.Load() {
		return fmt.Errorf("%w (%s)", ErrPluginTimeout, rt.manifest.ID)
	}
	var intErr *goja.InterruptedError
	if errors.As(err, &intErr) {
		if rt.stopped.Load() {
			return ErrPluginStopped
		}
		return fmt.Errorf("%w: %v", ErrPluginTimeout, intErr.Value())
	}
	return err
}

func (rt *pluginRuntime) throwPermError(detail string) {
	panic(rt.vm.NewGoError(fmt.Errorf("%w: %s", ErrPermissionDenied, detail)))
}

func (rt *pluginRuntime) throwError(err error) {
	panic(rt.vm.NewGoError(err))
}

func (rt *pluginRuntime) installUtoolsSandbox() error {
	vm := rt.vm
	utools := vm.NewObject()

	_ = utools.Set("onPluginEnter", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			rt.onEnter = fn
		}
		return goja.Undefined()
	})
	_ = utools.Set("onInput", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			rt.onInput = fn
		}
		return goja.Undefined()
	})
	_ = utools.Set("onSearch", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			rt.onSearch = fn
		}
		return goja.Undefined()
	})
	_ = utools.Set("onAction", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			rt.onAction = fn
		}
		return goja.Undefined()
	})

	_ = utools.Set("md5", func(call goja.FunctionCall) goja.Value {
		raw := jsString(call.Argument(0))
		sum := md5.Sum([]byte(raw))
		return vm.ToValue(hex.EncodeToString(sum[:]))
	})

	_ = utools.Set("render", func(call goja.FunctionCall) goja.Value {
		arg := call.Argument(0)
		if goja.IsUndefined(arg) || goja.IsNull(arg) {
			return goja.Undefined()
		}
		obj := arg.ToObject(vm)
		view := rt.decodePluginView(obj)
		rt.lastView = view
		rt.svc.recordAndEmitView(view)
		return goja.Undefined()
	})

	// dbStorage (requires "storage" permission)
	dbStorage := vm.NewObject()
	_ = dbStorage.Set("getItem", func(call goja.FunctionCall) goja.Value {
		if !rt.hasPerm("storage") {
			rt.throwPermError("未声明 storage 权限")
		}
		key := jsString(call.Argument(0))
		val, ok := rt.svc.kv.get(rt.manifest.ID, key)
		if !ok {
			return goja.Null()
		}
		return vm.ToValue(val)
	})
	_ = dbStorage.Set("setItem", func(call goja.FunctionCall) goja.Value {
		if !rt.hasPerm("storage") {
			rt.throwPermError("未声明 storage 权限")
		}
		key := jsString(call.Argument(0))
		val := jsString(call.Argument(1))
		if err := rt.svc.kv.set(rt.manifest.ID, key, val); err != nil {
			rt.throwError(err)
		}
		return goja.Undefined()
	})
	_ = dbStorage.Set("removeItem", func(call goja.FunctionCall) goja.Value {
		if !rt.hasPerm("storage") {
			rt.throwPermError("未声明 storage 权限")
		}
		key := jsString(call.Argument(0))
		if err := rt.svc.kv.remove(rt.manifest.ID, key); err != nil {
			rt.throwError(err)
		}
		return goja.Undefined()
	})
	_ = utools.Set("dbStorage", dbStorage)

	// httpRequest (requires "http:<domain>" or "http:*")
	_ = utools.Set("httpRequest", func(call goja.FunctionCall) goja.Value {
		if !rt.httpWildcard && len(rt.httpDomains) == 0 {
			rt.throwPermError("未声明 http 网络权限")
		}
		arg := call.Argument(0)
		if goja.IsUndefined(arg) || goja.IsNull(arg) {
			rt.throwError(errors.New("httpRequest 参数不能为空"))
		}
		return rt.handleHTTPRequest(arg.ToObject(vm))
	})

	// addTodo (requires "todo")
	_ = utools.Set("addTodo", func(call goja.FunctionCall) goja.Value {
		if !rt.hasPerm("todo") {
			rt.throwPermError("未声明 todo 权限")
		}
		arg := call.Argument(0)
		if goja.IsUndefined(arg) || goja.IsNull(arg) {
			rt.throwError(errors.New("addTodo 参数不能为空"))
		}
		obj := arg.ToObject(vm)
		title := strings.TrimSpace(objString(obj, "title"))
		if title == "" {
			rt.throwError(errors.New("待办标题不能为空"))
		}
		note := strings.TrimSpace(objString(obj, "note"))
		var attachments [][3]string
		if attVal := obj.Get("attachments"); attVal != nil && !goja.IsUndefined(attVal) && !goja.IsNull(attVal) {
			attArr := attVal.ToObject(vm)
			n := int(objInt64(attArr, "length"))
			for i := 0; i < n && i < 16; i++ {
				elem := attArr.Get(fmt.Sprintf("%d", i))
				if elem == nil || goja.IsUndefined(elem) || goja.IsNull(elem) {
					continue
				}
				eo := elem.ToObject(vm)
				kind := strings.TrimSpace(objString(eo, "kind"))
				target := strings.TrimSpace(objString(eo, "target"))
				label := strings.TrimSpace(objString(eo, "label"))
				if target == "" {
					continue
				}
				if kind == "" {
					kind = "url"
				}
				if kind != "url" {
					rt.throwPermError("插件沙箱仅允许向待办添加 http/https 网页链接附件")
				}
				if !netutil.IsValidHTTPURL(target) {
					rt.throwError(errors.New("待办链接附件不是合法的 http/https 地址"))
				}
				parsedAttURL, parseErr := url.Parse(target)
				if parseErr != nil || parsedAttURL.Host == "" {
					rt.throwError(errors.New("待办链接附件主机地址无效"))
				}
				if hostErr := netutil.ValidatePublicHost(parsedAttURL.Host); hostErr != nil {
					rt.throwError(hostErr)
				}
				if label == "" {
					label = target
				}
				attachments = append(attachments, [3]string{kind, label, target})
			}
		}
		todoID, err := rt.svc.createTodoFromPlugin(rt.manifest.ID, title, note, attachments)
		if err != nil {
			rt.throwError(err)
		}
		return vm.ToValue(todoID)
	})

	// Floating window controls (require "floatingWindow" + strict windowID -> ownerPluginID verification)
	_ = utools.Set("onFloatingInput", func(call goja.FunctionCall) goja.Value {
		if !rt.hasPerm("floatingWindow") {
			rt.throwPermError("未声明 floatingWindow 权限")
		}
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			rt.onFloatingInput = fn
		}
		return goja.Undefined()
	})
	_ = utools.Set("openFloating", func(call goja.FunctionCall) goja.Value {
		if !rt.hasPerm("floatingWindow") {
			rt.throwPermError("未声明 floatingWindow 权限")
		}
		arg := call.Argument(0)
		if goja.IsUndefined(arg) || goja.IsNull(arg) {
			rt.throwError(errors.New("openFloating 参数不能为空"))
		}
		obj := arg.ToObject(vm)
		spec := FloatingWindowSpec{
			ID:          strings.TrimSpace(objString(obj, "id")),
			PluginID:    rt.manifest.ID,
			Kind:        strings.TrimSpace(objString(obj, "kind")),
			Title:       strings.TrimSpace(objString(obj, "title")),
			Width:       int(objInt64(obj, "width")),
			Height:      int(objInt64(obj, "height")),
			AlwaysOnTop: objBool(obj, "alwaysOnTop"),
			Text:        objString(obj, "text"),
		}
		if err := rt.svc.openFloatingByPlugin(rt.manifest.ID, spec); err != nil {
			rt.throwError(err)
		}
		return goja.Undefined()
	})
	_ = utools.Set("closeFloating", func(call goja.FunctionCall) goja.Value {
		if !rt.hasPerm("floatingWindow") {
			rt.throwPermError("未声明 floatingWindow 权限")
		}
		winID := strings.TrimSpace(jsString(call.Argument(0)))
		if err := rt.svc.closeFloatingByPlugin(rt.manifest.ID, winID); err != nil {
			rt.throwError(err)
		}
		return goja.Undefined()
	})
	_ = utools.Set("syncFloatingText", func(call goja.FunctionCall) goja.Value {
		if !rt.hasPerm("floatingWindow") {
			rt.throwPermError("未声明 floatingWindow 权限")
		}
		winID := strings.TrimSpace(jsString(call.Argument(0)))
		text := jsString(call.Argument(1))
		if err := rt.svc.syncFloatingTextByPlugin(rt.manifest.ID, winID, text); err != nil {
			rt.throwError(err)
		}
		return goja.Undefined()
	})

	// openExternal (requires matching http:<domain> / http:* or "openExternal" + valid HTTP URL)
	_ = utools.Set("openExternal", func(call goja.FunctionCall) goja.Value {
		rawURL := strings.TrimSpace(jsString(call.Argument(0)))
		if !netutil.IsValidHTTPURL(rawURL) {
			rt.throwError(errors.New("仅允许打开合法的 http/https 外部链接"))
		}
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" {
			rt.throwError(errors.New("无效的外部链接地址"))
		}
		if err := netutil.ValidatePublicHost(u.Host); err != nil {
			rt.throwError(err)
		}
		if !rt.hasPerm("openExternal") && !rt.canAccessHTTPDomain(u.Host) {
			rt.throwPermError("无权打开该域名的外部链接")
		}
		if err := osopen.OpenURL(rawURL); err != nil {
			rt.throwError(err)
		}
		return goja.Undefined()
	})

	// Strictly expose media/music capabilities ONLY to plugins declaring "audio" permission.
	// External third-party plugins never receive raw mediaSrv.Token() values; they receive opaque
	// latch-bili:// descriptors that Go resolves internally.
	if rt.hasPerm("audio") {
		_ = utools.Set("biliCoverUrl", func(call goja.FunctionCall) goja.Value {
			pic := jsString(call.Argument(0))
			if rt.isBuiltin {
				return vm.ToValue(rt.svc.buildBiliCoverURL(pic))
			}
			norm, ok := normalizeBiliCoverInput(pic)
			if !ok {
				return vm.ToValue("")
			}
			return vm.ToValue("latch-bili://cover?url=" + url.QueryEscape(norm))
		})
		_ = utools.Set("biliAudioUrl", func(call goja.FunctionCall) goja.Value {
			bvid := strings.TrimSpace(jsString(call.Argument(0)))
			var cid int64
			if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
				cid = call.Argument(1).ToInteger()
			}
			if rt.isBuiltin {
				return vm.ToValue(rt.svc.buildBiliAudioURL(bvid, cid))
			}
			if !isValidBVID(bvid) {
				return vm.ToValue("")
			}
			if cid > 0 {
				return vm.ToValue(fmt.Sprintf("latch-bili://audio?bvid=%s&cid=%d", bvid, cid))
			}
			return vm.ToValue("latch-bili://audio?bvid=" + bvid)
		})

		musicObj := vm.NewObject()
		_ = musicObj.Set("getState", func(call goja.FunctionCall) goja.Value {
			return encodeMusicStateJS(vm, rt.svc.MusicGetState(), rt.isBuiltin)
		})
		_ = musicObj.Set("play", func(call goja.FunctionCall) goja.Value {
			arg := call.Argument(0)
			if !goja.IsUndefined(arg) && !goja.IsNull(arg) {
				st := rt.decodeMusicStateJS(arg.ToObject(vm))
				rt.svc.MusicPlay(st)
			}
			return goja.Undefined()
		})
		_ = musicObj.Set("sync", func(call goja.FunctionCall) goja.Value {
			arg := call.Argument(0)
			if !goja.IsUndefined(arg) && !goja.IsNull(arg) {
				st := rt.decodeMusicStateJS(arg.ToObject(vm))
				rt.svc.MusicSync(st)
			}
			return goja.Undefined()
		})
		_ = musicObj.Set("toggle", func(call goja.FunctionCall) goja.Value {
			rt.svc.MusicToggle()
			return goja.Undefined()
		})
		_ = musicObj.Set("next", func(call goja.FunctionCall) goja.Value {
			rt.svc.MusicNext()
			return goja.Undefined()
		})
		_ = musicObj.Set("prev", func(call goja.FunctionCall) goja.Value {
			rt.svc.MusicPrev()
			return goja.Undefined()
		})
		_ = musicObj.Set("seek", func(call goja.FunctionCall) goja.Value {
			rt.svc.MusicSeek(call.Argument(0).ToFloat())
			return goja.Undefined()
		})
		_ = musicObj.Set("setVolume", func(call goja.FunctionCall) goja.Value {
			vol := call.Argument(0).ToFloat()
			muted := false
			if len(call.Arguments) > 1 {
				muted = call.Argument(1).ToBoolean()
			}
			rt.svc.MusicSetVolume(vol, muted)
			return goja.Undefined()
		})
		_ = musicObj.Set("stop", func(call goja.FunctionCall) goja.Value {
			rt.svc.MusicStop()
			return goja.Undefined()
		})
		_ = utools.Set("music", musicObj)
	}

	return vm.Set("utools", utools)
}

func (rt *pluginRuntime) handleHTTPRequest(optsObj *goja.Object) goja.Value {
	vm := rt.vm
	rawURL := strings.TrimSpace(objString(optsObj, "url"))
	if !netutil.IsValidHTTPURL(rawURL) {
		rt.throwError(errors.New("无效的 HTTP/HTTPS 请求地址"))
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || parsedURL.Host == "" {
		rt.throwError(errors.New("无效的请求主机地址"))
	}
	if !rt.canAccessHTTPDomain(parsedURL.Host) {
		rt.throwPermError(fmt.Sprintf("插件无权请求域名 %s", parsedURL.Hostname()))
	}
	if err := netutil.ValidatePublicHost(parsedURL.Host); err != nil {
		rt.throwError(err)
	}

	method := strings.ToUpper(strings.TrimSpace(objString(optsObj, "method")))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead:
	default:
		rt.throwError(fmt.Errorf("不支持的 HTTP 方法 %s", method))
	}

	bodyStr := objString(optsObj, "body")
	var bodyReader io.Reader
	if bodyStr != "" {
		bodyReader = strings.NewReader(bodyStr)
	}

	req, err := http.NewRequestWithContext(rt.currentCallContext(), method, rawURL, bodyReader)
	if err != nil {
		rt.throwError(err)
	}

	if hdrVal := optsObj.Get("headers"); hdrVal != nil && !goja.IsUndefined(hdrVal) && !goja.IsNull(hdrVal) {
		hdrObj := hdrVal.ToObject(vm)
		for _, k := range hdrObj.Keys() {
			cleanKey := strings.TrimSpace(k)
			if cleanKey == "" {
				continue
			}
			req.Header.Set(cleanKey, objString(hdrObj, k))
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", netutil.DefaultUserAgent)
	}

	directCN := objBool(optsObj, "directCN")
	var baseClient *http.Client
	if rt.svc.customHTTPClient != nil {
		baseClient = rt.svc.customHTTPClient
	} else if directCN || netutil.IsDomesticHost(parsedURL.Host) {
		baseClient = rt.svc.directClient
	} else {
		baseClient = rt.svc.proxyClient
	}

	clientCopy := *baseClient
	prevRedirect := clientCopy.CheckRedirect
	clientCopy.CheckRedirect = func(nextReq *http.Request, via []*http.Request) error {
		if len(via) >= 8 {
			return netutil.ErrTooManyRedirects
		}
		if nextReq == nil || nextReq.URL == nil {
			return netutil.ErrPrivateOrInvalidHost
		}
		scheme := strings.ToLower(nextReq.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return netutil.ErrDisallowedScheme
		}
		if err := netutil.ValidatePublicHost(nextReq.URL.Host); err != nil {
			return err
		}
		if !rt.canAccessHTTPDomain(nextReq.URL.Host) {
			return fmt.Errorf("%w: 重定向目标 %s 超出插件域名白名单", ErrPermissionDenied, nextReq.URL.Hostname())
		}
		if prevRedirect != nil {
			return prevRedirect(nextReq, via)
		}
		return nil
	}

	resp, err := clientCopy.Do(req)
	if err != nil {
		rt.throwError(err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxPluginHTTPBodyBytes+1))
	if err != nil {
		rt.throwError(err)
	}
	if len(respBytes) > maxPluginHTTPBodyBytes {
		rt.throwError(errors.New("HTTP 响应体积超过 4MB 安全上限"))
	}

	out := vm.NewObject()
	_ = out.Set("status", resp.StatusCode)
	_ = out.Set("body", string(respBytes))

	hdrOut := vm.NewObject()
	for k, vals := range resp.Header {
		if len(vals) > 0 {
			_ = hdrOut.Set(strings.ToLower(k), strings.Join(vals, ", "))
		}
	}
	_ = out.Set("headers", hdrOut)
	return out
}

func (rt *pluginRuntime) decodePluginView(obj *goja.Object) PluginView {
	vm := rt.vm
	view := PluginView{
		PluginID:   rt.manifest.ID,
		Title:      strings.TrimSpace(objString(obj, "title")),
		Status:     objString(obj, "status"),
		EmptyTitle: objString(obj, "emptyTitle"),
		EmptySub:   objString(obj, "emptySub"),
		Revision:   rt.svc.nextViewRevision(),
	}
	if view.Title == "" {
		view.Title = rt.manifest.Name
	}

	if actVal := obj.Get("actions"); actVal != nil && !goja.IsUndefined(actVal) && !goja.IsNull(actVal) {
		view.Actions = decodeActionsJS(vm, actVal.ToObject(vm))
	}

	if searchVal := obj.Get("search"); searchVal != nil && !goja.IsUndefined(searchVal) && !goja.IsNull(searchVal) {
		so := searchVal.ToObject(vm)
		spec := &PluginSearchSpec{
			Placeholder: objString(so, "placeholder"),
			Value:       objString(so, "value"),
			ButtonLabel: objString(so, "buttonLabel"),
		}
		if chipsVal := so.Get("chips"); chipsVal != nil && !goja.IsUndefined(chipsVal) && !goja.IsNull(chipsVal) {
			co := chipsVal.ToObject(vm)
			n := int(objInt64(co, "length"))
			for i := 0; i < n && i < 24; i++ {
				c := strings.TrimSpace(jsString(co.Get(fmt.Sprintf("%d", i))))
				if c != "" {
					spec.Chips = append(spec.Chips, c)
				}
			}
		}
		view.Search = spec
	}

	if edVal := obj.Get("editor"); edVal != nil && !goja.IsUndefined(edVal) && !goja.IsNull(edVal) {
		eo := edVal.ToObject(vm)
		view.Editor = &PluginEditorSpec{
			Value:       objString(eo, "value"),
			Placeholder: objString(eo, "placeholder"),
		}
	}

	if banVal := obj.Get("banner"); banVal != nil && !goja.IsUndefined(banVal) && !goja.IsNull(banVal) {
		bo := banVal.ToObject(vm)
		text := strings.TrimSpace(objString(bo, "text"))
		if text != "" {
			actID := objString(bo, "actionId")
			if actID == "" {
				actID = objString(bo, "actionID")
			}
			view.Banner = &PluginBanner{
				Text:        text,
				ActionID:    actID,
				ActionLabel: objString(bo, "actionLabel"),
			}
		}
	}

	if itemsVal := obj.Get("items"); itemsVal != nil && !goja.IsUndefined(itemsVal) && !goja.IsNull(itemsVal) {
		ioObj := itemsVal.ToObject(vm)
		n := int(objInt64(ioObj, "length"))
		if n > 0 {
			maxItems := min(n, 200)
			view.Items = make([]PluginListItem, 0, maxItems)
			for i := 0; i < maxItems; i++ {
				ev := ioObj.Get(fmt.Sprintf("%d", i))
				if ev == nil || goja.IsUndefined(ev) || goja.IsNull(ev) {
					continue
				}
				eo := ev.ToObject(vm)
				rawCover := objString(eo, "coverUrl")
				if rawCover == "" {
					rawCover = objString(eo, "coverURL")
				}
				li := PluginListItem{
					ID:       objString(eo, "id"),
					Title:    objString(eo, "title"),
					Subtitle: objString(eo, "subtitle"),
					Badge:    objString(eo, "badge"),
					CoverURL: rt.sanitizeCoverURL(rawCover),
				}
				if itemActs := eo.Get("actions"); itemActs != nil && !goja.IsUndefined(itemActs) && !goja.IsNull(itemActs) {
					li.Actions = decodeActionsJS(vm, itemActs.ToObject(vm))
				}
				view.Items = append(view.Items, li)
			}
		}
	}

	return view
}

func decodeActionsJS(vm *goja.Runtime, arrObj *goja.Object) []PluginAction {
	n := int(objInt64(arrObj, "length"))
	if n <= 0 {
		return nil
	}
	limit := min(n, 16)
	out := make([]PluginAction, 0, limit)
	for i := 0; i < limit; i++ {
		v := arrObj.Get(fmt.Sprintf("%d", i))
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			continue
		}
		ao := v.ToObject(vm)
		id := strings.TrimSpace(objString(ao, "id"))
		label := strings.TrimSpace(objString(ao, "label"))
		if id == "" || label == "" {
			continue
		}
		out = append(out, PluginAction{
			ID:      id,
			Label:   label,
			Primary: objBool(ao, "primary"),
		})
	}
	return out
}

// sanitizeCoverURL strips any untrusted, internal/loopback, or unpermitted CoverURL returned by a plugin
// to completely eliminate host-side CoverURL SSRF.
func (rt *pluginRuntime) sanitizeCoverURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if rt.hasPerm("audio") {
		if strings.HasPrefix(trimmed, "latch-bili://cover") || strings.HasPrefix(trimmed, "mybox-bili://cover") {
			if u, err := url.Parse(trimmed); err == nil {
				return rt.svc.buildBiliCoverURL(u.Query().Get("url"))
			}
			return ""
		}
		if rt.svc.isVerifiedProtectedCoverURL(trimmed) {
			return trimmed
		}
	}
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
	if !rt.canAccessHTTPDomain(u.Host) {
		return ""
	}
	return trimmed
}

func (rt *pluginRuntime) validateAndResolveAudioURL(rawAudio, bvid string, cid int64) string {
	trimmed := strings.TrimSpace(rawAudio)
	if trimmed == "" {
		return ""
	}
	if rt.hasPerm("audio") {
		if strings.HasPrefix(trimmed, "latch-bili://audio") || strings.HasPrefix(trimmed, "mybox-bili://audio") {
			u, err := url.Parse(trimmed)
			if err != nil {
				return ""
			}
			qBvid := strings.TrimSpace(u.Query().Get("bvid"))
			if qBvid == "" {
				qBvid = bvid
			}
			qCid := cid
			if rawCid := strings.TrimSpace(u.Query().Get("cid")); rawCid != "" {
				if parsedCid, err := strconv.ParseInt(rawCid, 10, 64); err == nil && parsedCid > 0 {
					qCid = parsedCid
				}
			}
			return rt.svc.buildBiliAudioURL(qBvid, qCid)
		}
		if rt.svc.isVerifiedProtectedAudioURL(trimmed) {
			return trimmed
		}
		if isLoopbackPathURL(trimmed, "/bili/audio") && isValidBVID(bvid) {
			return rt.svc.buildBiliAudioURL(bvid, cid)
		}
	}
	if !netutil.IsValidHTTPURL(trimmed) {
		rt.throwError(errors.New("无效的音频流地址"))
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		rt.throwError(errors.New("无效的音频流主机地址"))
	}
	if err := netutil.ValidatePublicHost(u.Host); err != nil {
		rt.throwError(err)
	}
	if !rt.canAccessHTTPDomain(u.Host) {
		rt.throwPermError(fmt.Sprintf("插件无权播放域名 %s 的音频流", u.Hostname()))
	}
	return trimmed
}

func (rt *pluginRuntime) callEnter(featureCode, payload string) (PluginView, error) {
	var out PluginView
	err := rt.runGuarded(func() error {
		if rt.onEnter != nil {
			ctxObj := rt.vm.NewObject()
			_ = ctxObj.Set("code", featureCode)
			_ = ctxObj.Set("payload", payload)
			if _, err := rt.onEnter(goja.Undefined(), ctxObj); err != nil {
				return err
			}
		}
		out = rt.lastView
		return nil
	})
	return out, err
}

func (rt *pluginRuntime) callInput(val string) (PluginView, error) {
	var out PluginView
	err := rt.runGuarded(func() error {
		if rt.onInput != nil {
			if _, err := rt.onInput(goja.Undefined(), rt.vm.ToValue(val)); err != nil {
				return err
			}
		}
		out = rt.lastView
		return nil
	})
	return out, err
}

func (rt *pluginRuntime) callSearch(query string) (PluginView, error) {
	var out PluginView
	err := rt.runGuarded(func() error {
		if rt.onSearch != nil {
			if _, err := rt.onSearch(goja.Undefined(), rt.vm.ToValue(query)); err != nil {
				return err
			}
		}
		out = rt.lastView
		return nil
	})
	return out, err
}

func (rt *pluginRuntime) callAction(actionID, itemID string) (PluginView, error) {
	var out PluginView
	err := rt.runGuarded(func() error {
		if rt.onAction != nil {
			ev := rt.vm.NewObject()
			_ = ev.Set("actionId", actionID)
			_ = ev.Set("itemId", itemID)
			if _, err := rt.onAction(goja.Undefined(), ev); err != nil {
				return err
			}
		}
		out = rt.lastView
		return nil
	})
	return out, err
}

func (rt *pluginRuntime) callFloatingInput(windowID, text string) (PluginView, error) {
	var out PluginView
	err := rt.runGuarded(func() error {
		if rt.onFloatingInput != nil {
			ev := rt.vm.NewObject()
			_ = ev.Set("id", windowID)
			_ = ev.Set("text", text)
			if _, err := rt.onFloatingInput(goja.Undefined(), ev); err != nil {
				return err
			}
		}
		out = rt.lastView
		return nil
	})
	return out, err
}

func encodeMusicStateJS(vm *goja.Runtime, st MusicState, isBuiltin bool) goja.Value {
	obj := vm.NewObject()
	arr := vm.NewArray()
	for i, tr := range st.Queue {
		coverURL := tr.CoverURL
		audioURL := tr.AudioURL
		if !isBuiltin {
			coverURL = redactProtectedURLForExternalJS(coverURL, tr.Pic, tr.BVID, tr.CID, true)
			audioURL = redactProtectedURLForExternalJS(audioURL, tr.Pic, tr.BVID, tr.CID, false)
		}
		to := vm.NewObject()
		_ = to.Set("bvid", tr.BVID)
		_ = to.Set("cid", tr.CID)
		_ = to.Set("title", tr.Title)
		_ = to.Set("author", tr.Author)
		_ = to.Set("duration", tr.Duration)
		_ = to.Set("play", tr.Play)
		_ = to.Set("pic", tr.Pic)
		_ = to.Set("coverUrl", coverURL)
		_ = to.Set("audioUrl", audioURL)
		_ = arr.Set(fmt.Sprintf("%d", i), to)
	}
	_ = obj.Set("queue", arr)
	_ = obj.Set("index", st.Index)
	_ = obj.Set("playing", st.Playing)
	_ = obj.Set("loading", st.Loading)
	_ = obj.Set("positionSec", st.PositionSec)
	_ = obj.Set("durationSec", st.DurationSec)
	_ = obj.Set("volume", st.Volume)
	_ = obj.Set("muted", st.Muted)
	_ = obj.Set("error", st.Error)
	return obj
}

func redactProtectedURLForExternalJS(rawURL, pic, bvid string, cid int64, isCover bool) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	isLoop := h == "127.0.0.1" || h == "::1" || h == "localhost"
	if !isLoop && u.Query().Get("token") == "" {
		return rawURL
	}
	if isCover {
		if norm, ok := normalizeBiliCoverInput(pic); ok {
			return "latch-bili://cover?url=" + url.QueryEscape(norm)
		}
		return ""
	}
	if isValidBVID(strings.TrimSpace(bvid)) {
		if cid > 0 {
			return fmt.Sprintf("latch-bili://audio?bvid=%s&cid=%d", strings.TrimSpace(bvid), cid)
		}
		return "latch-bili://audio?bvid=" + strings.TrimSpace(bvid)
	}
	return ""
}

func (rt *pluginRuntime) decodeMusicStateJS(obj *goja.Object) MusicState {
	vm := rt.vm
	st := MusicState{
		Index:       int(objInt64(obj, "index")),
		Playing:     objBool(obj, "playing"),
		Loading:     objBool(obj, "loading"),
		PositionSec: objFloat64(obj, "positionSec"),
		DurationSec: objFloat64(obj, "durationSec"),
		Volume:      objFloat64(obj, "volume"),
		Muted:       objBool(obj, "muted"),
		Error:       objString(obj, "error"),
	}
	if qVal := obj.Get("queue"); qVal != nil && !goja.IsUndefined(qVal) && !goja.IsNull(qVal) {
		qObj := qVal.ToObject(vm)
		n := int(objInt64(qObj, "length"))
		if n > 0 {
			limit := min(n, 500)
			st.Queue = make([]MusicTrack, 0, limit)
			for i := 0; i < limit; i++ {
				tv := qObj.Get(fmt.Sprintf("%d", i))
				if tv == nil || goja.IsUndefined(tv) || goja.IsNull(tv) {
					continue
				}
				to := tv.ToObject(vm)
				bvid := strings.TrimSpace(objString(to, "bvid"))
				cid := objInt64(to, "cid")
				rawCover := objString(to, "coverUrl")
				if rawCover == "" {
					rawCover = objString(to, "coverURL")
				}
				rawAudio := objString(to, "audioUrl")
				if rawAudio == "" {
					rawAudio = objString(to, "audioURL")
				}
				st.Queue = append(st.Queue, MusicTrack{
					BVID:     bvid,
					CID:      cid,
					Title:    objString(to, "title"),
					Author:   objString(to, "author"),
					Duration: objString(to, "duration"),
					Play:     objInt64(to, "play"),
					Pic:      objString(to, "pic"),
					CoverURL: rt.sanitizeCoverURL(rawCover),
					AudioURL: rt.validateAndResolveAudioURL(rawAudio, bvid, cid),
				})
			}
		}
	}
	return st
}

func jsString(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return ""
	}
	return v.String()
}

func objString(obj *goja.Object, key string) string {
	if obj == nil {
		return ""
	}
	return jsString(obj.Get(key))
}

func objInt64(obj *goja.Object, key string) int64 {
	if obj == nil {
		return 0
	}
	v := obj.Get(key)
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return 0
	}
	return v.ToInteger()
}

func objFloat64(obj *goja.Object, key string) float64 {
	if obj == nil {
		return 0
	}
	v := obj.Get(key)
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return 0
	}
	return v.ToFloat()
}

func objBool(obj *goja.Object, key string) bool {
	if obj == nil {
		return false
	}
	v := obj.Get(key)
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return false
	}
	return v.ToBoolean()
}
