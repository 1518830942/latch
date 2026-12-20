package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxIcons is the default upper bound of in-memory cached icons before FIFO eviction.
	DefaultMaxIcons = 512

	tokenByteLen = 32
	tokenHexLen  = tokenByteLen * 2
)

type iconEntry struct {
	data        []byte
	etag        string
	contentType string
	seq         uint64
}

type iconQueueItem struct {
	key string
	seq uint64
}

type protectedRoute struct {
	pattern string
	handler http.HandlerFunc
}

// Server hosts whitelisted local files, protected custom streams, and a zero-blocking
// in-memory icon cache over 127.0.0.1:<ephemeral-port> guarded by a per-launch random token.
type Server struct {
	addr       string
	baseURL    string
	token      string
	tokenBytes [tokenHexLen]byte

	httpSrv *http.Server
	wg      sync.WaitGroup

	routeMu sync.Mutex
	routes  []protectedRoute
	mux     atomic.Pointer[http.ServeMux]

	iconMu    sync.RWMutex
	maxIcons  int
	iconSeq   uint64
	icons     map[string]iconEntry
	iconOrder []iconQueueItem

	fileMu sync.RWMutex
	files  map[string]string
}

// Start launches the loopback media server bound strictly to 127.0.0.1:0 with a 32-byte random hex token.
func Start() (*Server, error) {
	var rawToken [tokenByteLen]byte
	if _, err := rand.Read(rawToken[:]); err != nil {
		return nil, fmt.Errorf("media: generate random token: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("media: listen loopback: %w", err)
	}

	tokenHex := hex.EncodeToString(rawToken[:])
	addr := ln.Addr().String()

	s := &Server{
		addr:     addr,
		baseURL:  "http://" + addr,
		token:    tokenHex,
		maxIcons: DefaultMaxIcons,
		icons:    make(map[string]iconEntry, 64),
		files:    make(map[string]string, 16),
	}
	copy(s.tokenBytes[:], tokenHex)

	s.routes = []protectedRoute{
		{pattern: "/icon", handler: s.handleIcon},
		{pattern: "/file", handler: s.handleFile},
	}
	s.rebuildMuxLocked()

	s.httpSrv = &http.Server{
		Addr:              addr,
		Handler:           http.HandlerFunc(s.serveProtectedGateway),
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_ = s.httpSrv.Serve(ln)
	}()

	return s, nil
}

// Addr returns the bound loopback host:port (e.g. "127.0.0.1:54321").
func (s *Server) Addr() string {
	if s == nil {
		return ""
	}
	return s.addr
}

// BaseURL returns the base loopback HTTP origin without trailing slash (e.g. "http://127.0.0.1:54321").
func (s *Server) BaseURL() string {
	if s == nil {
		return ""
	}
	return s.baseURL
}

// Token returns the 32-byte (64-hex-char) startup authentication token.
// Never expose this value to untrusted displays or unprivileged plugins.
func (s *Server) Token() string {
	if s == nil {
		return ""
	}
	return s.token
}

// SetMaxIcons adjusts the maximum number of cached icons and immediately evicts excess oldest entries.
func (s *Server) SetMaxIcons(limit int) {
	if s == nil {
		return
	}
	if limit <= 0 {
		limit = DefaultMaxIcons
	}
	s.iconMu.Lock()
	defer s.iconMu.Unlock()
	s.maxIcons = limit
	s.evictExcessIconsLocked()
}

// HandleProtected mounts a custom HTTP handler behind automatic constant-time ?token= verification.
func (s *Server) HandleProtected(pattern string, h http.HandlerFunc) {
	if s == nil || pattern == "" || h == nil {
		return
	}
	s.routeMu.Lock()
	defer s.routeMu.Unlock()

	replaced := false
	for i := range s.routes {
		if s.routes[i].pattern == pattern {
			s.routes[i].handler = h
			replaced = true
			break
		}
	}
	if !replaced {
		s.routes = append(s.routes, protectedRoute{
			pattern: pattern,
			handler: h,
		})
	}
	s.rebuildMuxLocked()
}

func (s *Server) rebuildMuxLocked() {
	mux := http.NewServeMux()
	for _, rt := range s.routes {
		mux.HandleFunc(rt.pattern, rt.handler)
	}
	s.mux.Store(mux)
}

// BuildProtectedURL assembles BaseURL() + path + ?token=<token>&... without mutating query.
func (s *Server) BuildProtectedURL(path string, query url.Values) string {
	if s == nil {
		return ""
	}
	var existingRaw string
	if qIdx := strings.IndexByte(path, '?'); qIdx >= 0 {
		existingRaw = path[qIdx+1:]
		path = path[:qIdx]
	}
	if path == "" {
		path = "/"
	} else if path[0] != '/' {
		path = "/" + path
	}

	merged := make(url.Values, len(query)+1)
	if existingRaw != "" {
		if parsed, err := url.ParseQuery(existingRaw); err == nil {
			for k, vals := range parsed {
				if k == "token" {
					continue
				}
				merged[k] = slices.Clone(vals)
			}
		}
	}
	for k, vals := range query {
		if k == "token" {
			continue
		}
		merged[k] = slices.Clone(vals)
	}

	var sb strings.Builder
	rest := merged.Encode()
	sb.Grow(len(s.baseURL) + len(path) + 7 + tokenHexLen + 1 + len(rest))
	sb.WriteString(s.baseURL)
	sb.WriteString(path)
	sb.WriteString("?token=")
	sb.WriteString(s.token)
	if rest != "" {
		sb.WriteByte('&')
		sb.WriteString(rest)
	}
	return sb.String()
}

// RegisterIcon deep-copies pngBytes into the bounded in-memory cache, computes a fresh content ETag,
// and returns a token-protected loopback URL with key URL-escaped.
func (s *Server) RegisterIcon(key string, pngBytes []byte) string {
	if s == nil || key == "" || len(pngBytes) == 0 {
		return ""
	}
	cloned := slices.Clone(pngBytes)
	sum := sha256.Sum256(cloned)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	ctype := detectIconContentType(cloned)

	s.iconMu.Lock()
	s.iconSeq++
	seq := s.iconSeq
	s.icons[key] = iconEntry{
		data:        cloned,
		etag:        etag,
		contentType: ctype,
		seq:         seq,
	}
	s.iconOrder = append(s.iconOrder, iconQueueItem{
		key: key,
		seq: seq,
	})
	s.evictExcessIconsLocked()
	s.iconMu.Unlock()

	return s.baseURL + "/icon?token=" + s.token + "&key=" + url.QueryEscape(key)
}

func (s *Server) evictExcessIconsLocked() {
	for len(s.icons) > s.maxIcons && len(s.iconOrder) > 0 {
		front := s.iconOrder[0]
		s.iconOrder[0] = iconQueueItem{}
		s.iconOrder = s.iconOrder[1:]
		if cur, ok := s.icons[front.key]; ok && cur.seq == front.seq {
			delete(s.icons, front.key)
		}
	}
	if cap(s.iconOrder) > s.maxIcons*4 && len(s.iconOrder) <= s.maxIcons*2 {
		s.iconOrder = slices.Clone(s.iconOrder)
	}
}

// CachedIcon performs a non-blocking O(1) pure-memory RLock lookup, returning an isolated copy
// of the cached icon bytes so Native UI threads never block on disk I/O or alias internal buffers.
func (s *Server) CachedIcon(key string) ([]byte, bool) {
	if s == nil || key == "" {
		return nil, false
	}
	s.iconMu.RLock()
	entry, ok := s.icons[key]
	s.iconMu.RUnlock()
	if !ok {
		return nil, false
	}
	return slices.Clone(entry.data), true
}

// CachedIconByURL resolves a protected /icon URL issued by this Server into cached icon bytes in memory.
func (s *Server) CachedIconByURL(rawURL string) ([]byte, bool) {
	key, ok := s.parseVerifiedParam(rawURL, "/icon", "key")
	if !ok {
		return nil, false
	}
	return s.CachedIcon(key)
}

// UnregisterIcon removes key from the in-memory icon cache so updated icons and new ETags take effect immediately.
func (s *Server) UnregisterIcon(key string) {
	if s == nil || key == "" {
		return
	}
	s.iconMu.Lock()
	delete(s.icons, key)
	s.iconMu.Unlock()
}

// RegisterFile whitelists filePath under logical id and returns its token-protected loopback URL.
func (s *Server) RegisterFile(id, filePath string) string {
	if s == nil || id == "" || filePath == "" {
		return ""
	}
	cleaned := filepath.Clean(filePath)
	s.fileMu.Lock()
	s.files[id] = cleaned
	s.fileMu.Unlock()

	return s.baseURL + "/file?token=" + s.token + "&id=" + url.QueryEscape(id)
}

// UnregisterFile removes id from the local file hosting whitelist.
func (s *Server) UnregisterFile(id string) {
	if s == nil || id == "" {
		return
	}
	s.fileMu.Lock()
	delete(s.files, id)
	s.fileMu.Unlock()
}

// FilePathByURL resolves a protected /file URL issued by this Server back to its whitelisted local path.
func (s *Server) FilePathByURL(rawURL string) (string, bool) {
	id, ok := s.parseVerifiedParam(rawURL, "/file", "id")
	if !ok {
		return "", false
	}
	s.fileMu.RLock()
	p, exists := s.files[id]
	s.fileMu.RUnlock()
	return p, exists
}

// Close gracefully shuts down the loopback HTTP server and waits for the Serve goroutine to exit.
// Passing a nil ctx safely defaults to context.Background().
func (s *Server) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	err := s.httpSrv.Shutdown(ctx)
	if err != nil {
		_ = s.httpSrv.Close()
	}
	s.wg.Wait()
	return err
}

func (s *Server) serveProtectedGateway(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !s.verifyRawQueryToken(r.URL.RawQuery) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	mux := s.mux.Load()
	if mux == nil {
		http.NotFound(w, r)
		return
	}
	mux.ServeHTTP(w, r)
}

func (s *Server) handleIcon(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	key, ok := extractUnescapedParam(r.URL.RawQuery, "key")
	if !ok || key == "" {
		http.NotFound(w, r)
		return
	}

	s.iconMu.RLock()
	entry, exists := s.icons[key]
	s.iconMu.RUnlock()
	if !exists {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("ETag", entry.etag)
	w.Header().Set("Cache-Control", "private, no-cache")

	if etagMatches(r.Header.Get("If-None-Match"), entry.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", entry.contentType)
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(entry.data)
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	id, ok := extractUnescapedParam(r.URL.RawQuery, "id")
	if !ok || id == "" {
		http.NotFound(w, r)
		return
	}

	s.fileMu.RLock()
	filePath, exists := s.files[id]
	s.fileMu.RUnlock()
	if !exists {
		http.NotFound(w, r)
		return
	}

	f, err := os.Open(filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil || stat.IsDir() {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, r, filepath.Base(filePath), stat.ModTime(), f)
}

func (s *Server) parseVerifiedParam(rawURL, wantPath, paramName string) (string, bool) {
	if s == nil || rawURL == "" {
		return "", false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	if u.Scheme != "http" || u.Host != s.addr || u.Path != wantPath {
		return "", false
	}
	if !s.verifyRawQueryToken(u.RawQuery) {
		return "", false
	}
	val, ok := extractUnescapedParam(u.RawQuery, paramName)
	if !ok || val == "" {
		return "", false
	}
	return val, true
}

// verifyRawQueryToken extracts ?token= without heap allocations and compares it in constant time.
func (s *Server) verifyRawQueryToken(rawQuery string) bool {
	rawVal, ok := extractRawParam(rawQuery, "token")
	if !ok {
		return false
	}
	var candidate [tokenHexLen]byte
	if strings.IndexByte(rawVal, '%') < 0 {
		if len(rawVal) != tokenHexLen {
			return false
		}
		copy(candidate[:], rawVal)
	} else {
		n := 0
		for i := 0; i < len(rawVal); {
			if n >= tokenHexLen {
				return false
			}
			if rawVal[i] == '%' {
				if i+2 >= len(rawVal) {
					return false
				}
				hi, ok1 := fromHexChar(rawVal[i+1])
				lo, ok2 := fromHexChar(rawVal[i+2])
				if !ok1 || !ok2 {
					return false
				}
				candidate[n] = (hi << 4) | lo
				n++
				i += 3
				continue
			}
			if rawVal[i] == '+' {
				candidate[n] = ' '
			} else {
				candidate[n] = rawVal[i]
			}
			n++
			i++
		}
		if n != tokenHexLen {
			return false
		}
	}
	return subtle.ConstantTimeCompare(candidate[:], s.tokenBytes[:]) == 1
}

func fromHexChar(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func extractRawParam(rawQuery, key string) (string, bool) {
	rem := rawQuery
	for rem != "" {
		var pair string
		if amp := strings.IndexByte(rem, '&'); amp >= 0 {
			pair = rem[:amp]
			rem = rem[amp+1:]
		} else {
			pair = rem
			rem = ""
		}
		if eq := strings.IndexByte(pair, '='); eq >= 0 {
			if pair[:eq] == key {
				return pair[eq+1:], true
			}
		} else if pair == key {
			return "", true
		}
	}
	return "", false
}

func extractUnescapedParam(rawQuery, key string) (string, bool) {
	rawVal, ok := extractRawParam(rawQuery, key)
	if !ok {
		return "", false
	}
	if strings.IndexByte(rawVal, '%') < 0 && strings.IndexByte(rawVal, '+') < 0 {
		return rawVal, true
	}
	val, err := url.QueryUnescape(rawVal)
	if err != nil {
		return "", false
	}
	return val, true
}

func etagMatches(ifNoneMatch, currentETag string) bool {
	if ifNoneMatch == "" || currentETag == "" {
		return false
	}
	if strings.TrimSpace(ifNoneMatch) == "*" {
		return true
	}
	rem := ifNoneMatch
	for rem != "" {
		var part string
		if idx := strings.IndexByte(rem, ','); idx >= 0 {
			part = rem[:idx]
			rem = rem[idx+1:]
		} else {
			part = rem
			rem = ""
		}
		tag := strings.TrimSpace(part)
		tag = strings.TrimPrefix(tag, "W/")
		if tag == currentETag {
			return true
		}
	}
	return false
}

var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

func detectIconContentType(data []byte) string {
	if bytes.HasPrefix(data, pngMagic) {
		return "image/png"
	}
	ct := http.DetectContentType(data)
	if ct == "application/octet-stream" {
		return "image/png"
	}
	return ct
}
