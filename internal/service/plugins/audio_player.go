package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/audio"
	_ "github.com/egoist/mygo/audio/aac"
	_ "github.com/egoist/mygo/audio/flac"
	_ "github.com/egoist/mygo/audio/mp3"
	_ "github.com/egoist/mygo/audio/mp4"
)

const (
	defaultMusicVolume  = 0.85
	maxAudioStreamBytes = 96 * 1024 * 1024
)

type tempAudioFile struct {
	ioMu   sync.Mutex
	closed bool
	file   *os.File
	path   string
}

func (t *tempAudioFile) Read(p []byte) (int, error) {
	t.ioMu.Lock()
	defer t.ioMu.Unlock()
	if t.closed || t.file == nil {
		return 0, io.EOF
	}
	return t.file.Read(p)
}

func (t *tempAudioFile) Seek(offset int64, whence int) (int64, error) {
	t.ioMu.Lock()
	defer t.ioMu.Unlock()
	if t.closed || t.file == nil {
		return 0, os.ErrClosed
	}
	return t.file.Seek(offset, whence)
}

func (t *tempAudioFile) Close() error {
	t.ioMu.Lock()
	if t.closed {
		t.ioMu.Unlock()
		return nil
	}
	t.closed = true
	f := t.file
	t.file = nil
	p := t.path
	t.path = ""
	var err error
	if f != nil {
		err = f.Close()
	}
	t.ioMu.Unlock()

	if p != "" {
		_ = os.Remove(p)
	}
	return err
}

type audioEngine struct {
	bili          *biliMediaGateway
	tempDir       string
	hydrateFn     func(MusicTrack) MusicTrack
	localURLCheck func(string) bool

	mu          sync.Mutex
	closed      bool
	playSeq     uint64
	cancelFetch context.CancelFunc

	queue   []MusicTrack
	index   int
	playing bool
	loading bool
	posSec  float64
	durSec  float64
	volume  float64
	muted   bool
	errStr  string

	player   *audio.Player
	tempFile *tempAudioFile
	offEnd   func()

	cbMu     sync.RWMutex
	onChange func(MusicState)

	wg sync.WaitGroup
}

func newAudioEngine(
	bili *biliMediaGateway,
	tempDir string,
	hydrateFn func(MusicTrack) MusicTrack,
	localURLCheck func(string) bool,
) *audioEngine {
	if strings.TrimSpace(tempDir) == "" {
		tempDir = filepath.Join(os.TempDir(), "latch-audio")
	}
	_ = os.MkdirAll(tempDir, 0o700)
	return &audioEngine{
		bili:          bili,
		tempDir:       tempDir,
		hydrateFn:     hydrateFn,
		localURLCheck: localURLCheck,
		index:         -1,
		volume:        defaultMusicVolume,
	}
}

func normalizeQueueIndex(idx, n int) int {
	if n <= 0 {
		return -1
	}
	if idx < 0 {
		return 0
	}
	if idx >= n {
		return n - 1
	}
	return idx
}

func (e *audioEngine) setOnChange(fn func(MusicState)) {
	e.cbMu.Lock()
	e.onChange = fn
	e.cbMu.Unlock()
}

func (e *audioEngine) emitChange(st MusicState) {
	e.cbMu.RLock()
	fn := e.onChange
	e.cbMu.RUnlock()
	if fn != nil {
		fn(st)
	}
}

func (e *audioEngine) hydrateQueue(in []MusicTrack) []MusicTrack {
	if len(in) == 0 {
		return nil
	}
	out := make([]MusicTrack, len(in))
	for i := range in {
		if e.hydrateFn != nil {
			out[i] = e.hydrateFn(in[i])
		} else {
			out[i] = in[i]
		}
	}
	return out
}

func (e *audioEngine) snapshotLocked() MusicState {
	pos := e.posSec
	dur := e.durSec
	playing := e.playing
	if e.player != nil {
		if p := e.player.Position().Seconds(); p >= 0 {
			pos = p
			e.posSec = p
		}
		if d := e.player.Duration().Seconds(); d > 0 {
			dur = d
			e.durSec = d
		}
		if !e.loading {
			playing = e.player.Playing()
			e.playing = playing
		}
	}
	return MusicState{
		Queue:       slices.Clone(e.queue),
		Index:       e.index,
		Playing:     playing,
		Loading:     e.loading,
		PositionSec: max(0, pos),
		DurationSec: max(0, dur),
		Volume:      e.volume,
		Muted:       e.muted,
		Error:       e.errStr,
	}
}

func (e *audioEngine) detachActiveLocked() (*audio.Player, *tempAudioFile, func()) {
	e.playSeq++
	if e.cancelFetch != nil {
		e.cancelFetch()
		e.cancelFetch = nil
	}
	oldPlayer := e.player
	oldTemp := e.tempFile
	oldOff := e.offEnd
	e.player = nil
	e.tempFile = nil
	e.offEnd = nil
	return oldPlayer, oldTemp, oldOff
}

func releaseDetached(p *audio.Player, tf *tempAudioFile, off func()) {
	if off != nil {
		off()
	}
	if p != nil {
		p.Close()
	}
	if tf != nil {
		_ = tf.Close()
	}
}

func (e *audioEngine) getState() MusicState {
	e.mu.Lock()
	snap := e.snapshotLocked()
	e.mu.Unlock()
	return snap
}

func (e *audioEngine) play(state MusicState) {
	hydrated := e.hydrateQueue(state.Queue)

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	if state.Volume > 0 {
		e.volume = clampFloat(state.Volume, 0, 1)
	}
	oldP, oldT, oldOff := e.detachActiveLocked()

	if len(hydrated) == 0 {
		e.queue = nil
		e.index = -1
		e.playing = false
		e.loading = false
		e.posSec = 0
		e.durSec = 0
		e.errStr = ""
		snap := e.snapshotLocked()
		e.mu.Unlock()
		releaseDetached(oldP, oldT, oldOff)
		e.emitChange(snap)
		return
	}

	idx := normalizeQueueIndex(state.Index, len(hydrated))
	e.queue = hydrated
	e.index = idx
	e.posSec = 0
	e.durSec = 0
	e.errStr = ""

	wantPlay := state.Playing
	// When called via MusicPlay with a valid track, default to starting playback unless explicitly paused after sync.
	seq := e.playSeq
	track := e.queue[idx]
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFetch = cancel
	e.playing = wantPlay
	e.loading = true
	snap := e.snapshotLocked()
	e.wg.Add(1)
	e.mu.Unlock()

	releaseDetached(oldP, oldT, oldOff)
	e.emitChange(snap)

	go func() {
		defer e.wg.Done()
		e.loadAndActivateTrack(ctx, seq, track)
	}()
}

func (e *audioEngine) syncState(state MusicState) {
	hydrated := e.hydrateQueue(state.Queue)

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	if state.Volume > 0 {
		e.volume = clampFloat(state.Volume, 0, 1)
	}

	if len(hydrated) == 0 {
		oldP, oldT, oldOff := e.detachActiveLocked()
		e.queue = nil
		e.index = -1
		e.playing = false
		e.loading = false
		e.posSec = 0
		e.durSec = 0
		e.errStr = ""
		snap := e.snapshotLocked()
		e.mu.Unlock()
		releaseDetached(oldP, oldT, oldOff)
		e.emitChange(snap)
		return
	}

	idx := normalizeQueueIndex(state.Index, len(hydrated))
	sameCurrentTrack := false
	if (e.player != nil || e.loading) && e.index >= 0 && e.index < len(e.queue) {
		cur := e.queue[e.index]
		next := hydrated[idx]
		if (cur.BVID != "" && cur.BVID == next.BVID) || (cur.BVID == "" && cur.AudioURL != "" && cur.AudioURL == next.AudioURL) {
			sameCurrentTrack = true
		}
	}

	e.queue = hydrated
	e.index = idx

	if sameCurrentTrack {
		if !state.Playing && e.player != nil && e.playing {
			e.player.Pause()
			e.playing = false
		}
		snap := e.snapshotLocked()
		e.mu.Unlock()
		e.emitChange(snap)
		return
	}

	oldP, oldT, oldOff := e.detachActiveLocked()
	e.posSec = 0
	e.durSec = 0
	e.errStr = ""

	if !state.Playing {
		e.playing = false
		e.loading = false
		snap := e.snapshotLocked()
		e.mu.Unlock()
		releaseDetached(oldP, oldT, oldOff)
		e.emitChange(snap)
		return
	}

	seq := e.playSeq
	track := e.queue[idx]
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFetch = cancel
	e.playing = true
	e.loading = true
	snap := e.snapshotLocked()
	e.wg.Add(1)
	e.mu.Unlock()

	releaseDetached(oldP, oldT, oldOff)
	e.emitChange(snap)

	go func() {
		defer e.wg.Done()
		e.loadAndActivateTrack(ctx, seq, track)
	}()
}

func (e *audioEngine) toggle() {
	e.mu.Lock()
	if e.closed || len(e.queue) == 0 {
		e.mu.Unlock()
		return
	}
	e.index = normalizeQueueIndex(e.index, len(e.queue))

	if e.player != nil {
		if e.player.Playing() {
			e.player.Pause()
			e.playing = false
		} else {
			e.player.Play()
			e.playing = true
		}
		snap := e.snapshotLocked()
		e.mu.Unlock()
		e.emitChange(snap)
		return
	}

	if e.loading {
		e.playing = !e.playing
		snap := e.snapshotLocked()
		e.mu.Unlock()
		e.emitChange(snap)
		return
	}

	// Queue exists (e.g. restored from persistence) without an active stream yet: start loading & playing.
	oldP, oldT, oldOff := e.detachActiveLocked()
	seq := e.playSeq
	track := e.queue[e.index]
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFetch = cancel
	e.playing = true
	e.loading = true
	e.errStr = ""
	snap := e.snapshotLocked()
	e.wg.Add(1)
	e.mu.Unlock()

	releaseDetached(oldP, oldT, oldOff)
	e.emitChange(snap)

	go func() {
		defer e.wg.Done()
		e.loadAndActivateTrack(ctx, seq, track)
	}()
}

func (e *audioEngine) next() {
	e.mu.Lock()
	n := len(e.queue)
	if e.closed || n == 0 {
		e.mu.Unlock()
		return
	}
	var nextIdx int
	if e.index < 0 || e.index >= n {
		nextIdx = 0
	} else {
		nextIdx = (e.index + 1) % n
	}
	e.startIndexLocked(nextIdx)
}

func (e *audioEngine) prev() {
	e.mu.Lock()
	n := len(e.queue)
	if e.closed || n == 0 {
		e.mu.Unlock()
		return
	}
	// Strict boundary normalization: negative or out-of-bounds Index never triggers slice[-1] panic.
	var prevIdx int
	if e.index < 0 || e.index >= n {
		prevIdx = 0
	} else if e.index == 0 {
		prevIdx = n - 1
	} else {
		prevIdx = e.index - 1
	}
	e.startIndexLocked(prevIdx)
}

// startIndexLocked expects e.mu to be locked and unlocks e.mu before releasing resources & notifying.
func (e *audioEngine) startIndexLocked(idx int) {
	oldP, oldT, oldOff := e.detachActiveLocked()
	e.index = idx
	e.posSec = 0
	e.durSec = 0
	e.errStr = ""
	seq := e.playSeq
	track := e.queue[idx]
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFetch = cancel
	e.playing = true
	e.loading = true
	snap := e.snapshotLocked()
	e.wg.Add(1)
	e.mu.Unlock()

	releaseDetached(oldP, oldT, oldOff)
	e.emitChange(snap)

	go func() {
		defer e.wg.Done()
		e.loadAndActivateTrack(ctx, seq, track)
	}()
}

func (e *audioEngine) seek(sec float64) {
	if sec < 0 {
		sec = 0
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	if e.player != nil {
		target := time.Duration(sec * float64(time.Second))
		if dur := e.player.Duration(); dur > 0 && target > dur {
			target = dur
		}
		e.player.Seek(target)
		e.posSec = target.Seconds()
		e.errStr = ""
	} else if len(e.queue) > 0 {
		e.posSec = sec
	}
	snap := e.snapshotLocked()
	e.mu.Unlock()
	e.emitChange(snap)
}

func (e *audioEngine) setVolume(vol float64, muted bool) {
	clamped := clampFloat(vol, 0, 1)
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.volume = clamped
	e.muted = muted
	if e.player != nil {
		gain := clamped
		if muted {
			gain = 0
		}
		e.player.SetVolume(gain)
	}
	snap := e.snapshotLocked()
	e.mu.Unlock()
	e.emitChange(snap)
}

func (e *audioEngine) stop() {
	e.mu.Lock()
	oldP, oldT, oldOff := e.detachActiveLocked()
	e.playing = false
	e.loading = false
	e.posSec = 0
	e.errStr = ""
	snap := e.snapshotLocked()
	e.mu.Unlock()

	releaseDetached(oldP, oldT, oldOff)
	e.wg.Wait()
	e.purgeResidualTempFiles()
	e.emitChange(snap)
}

func (e *audioEngine) close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	oldP, oldT, oldOff := e.detachActiveLocked()
	e.playing = false
	e.loading = false
	e.mu.Unlock()

	releaseDetached(oldP, oldT, oldOff)
	e.wg.Wait()
	e.purgeResidualTempFiles()
}

func (e *audioEngine) purgeResidualTempFiles() {
	entries, err := os.ReadDir(e.tempDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.HasPrefix(entry.Name(), "bili-audio-") {
			_ = os.Remove(filepath.Join(e.tempDir, entry.Name()))
		}
	}
}

func (e *audioEngine) loadAndActivateTrack(ctx context.Context, seq uint64, track MusicTrack) {
	candidates, resolvedCID, err := e.resolveTrackCandidates(ctx, track)
	if err != nil {
		e.failSeq(seq, err)
		return
	}

	player, tf, err := e.downloadAndOpenWithFailover(ctx, candidates)
	if err != nil {
		e.failSeq(seq, err)
		return
	}

	e.mu.Lock()
	if e.closed || e.playSeq != seq {
		e.mu.Unlock()
		player.Close()
		_ = tf.Close()
		return
	}

	if resolvedCID > 0 && e.index >= 0 && e.index < len(e.queue) && e.queue[e.index].BVID == track.BVID && e.queue[e.index].CID == 0 {
		e.queue[e.index].CID = resolvedCID
		if e.hydrateFn != nil {
			e.queue[e.index] = e.hydrateFn(e.queue[e.index])
		}
	}

	gain := e.volume
	if e.muted {
		gain = 0
	}
	player.SetPrimary(true)
	player.SetVolume(gain)

	off := player.OnEnd(func() {
		e.handleTrackEnded(seq, player)
	})

	e.player = player
	e.tempFile = tf
	e.offEnd = off
	e.loading = false
	e.errStr = ""
	if d := player.Duration().Seconds(); d > 0 {
		e.durSec = d
	}

	if e.playing {
		player.Play()
	}
	snap := e.snapshotLocked()
	e.mu.Unlock()

	e.emitChange(snap)
}

func (e *audioEngine) failSeq(seq uint64, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	e.mu.Lock()
	if e.closed || e.playSeq != seq {
		e.mu.Unlock()
		return
	}
	e.loading = false
	e.playing = false
	e.errStr = err.Error()
	snap := e.snapshotLocked()
	e.mu.Unlock()
	e.emitChange(snap)
}

func (e *audioEngine) handleTrackEnded(seq uint64, p *audio.Player) {
	e.mu.Lock()
	if e.closed || e.playSeq != seq || e.player != p {
		e.mu.Unlock()
		return
	}

	streamErr := p.Err()
	oldP, oldT, oldOff := e.detachActiveLocked()

	if streamErr != nil {
		e.playing = false
		e.loading = false
		e.errStr = "音频播放中断: " + streamErr.Error()
		snap := e.snapshotLocked()
		e.mu.Unlock()
		releaseDetached(oldP, oldT, oldOff)
		e.emitChange(snap)
		return
	}

	if len(e.queue) <= 1 {
		e.playing = false
		e.loading = false
		e.posSec = 0
		snap := e.snapshotLocked()
		e.mu.Unlock()
		releaseDetached(oldP, oldT, oldOff)
		e.emitChange(snap)
		return
	}

	nextIdx := (normalizeQueueIndex(e.index, len(e.queue)) + 1) % len(e.queue)
	e.index = nextIdx
	e.posSec = 0
	e.durSec = 0
	e.errStr = ""
	nextSeq := e.playSeq
	nextTrack := e.queue[nextIdx]
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFetch = cancel
	e.playing = true
	e.loading = true
	snap := e.snapshotLocked()
	e.wg.Add(1)
	e.mu.Unlock()

	releaseDetached(oldP, oldT, oldOff)
	e.emitChange(snap)

	go func() {
		defer e.wg.Done()
		e.loadAndActivateTrack(ctx, nextSeq, nextTrack)
	}()
}

func (e *audioEngine) resolveTrackCandidates(ctx context.Context, track MusicTrack) ([]string, int64, error) {
	// If track has an explicit external/test AudioURL that is NOT our own /bili/audio proxy route, use it directly.
	rawAudio := strings.TrimSpace(track.AudioURL)
	isOwnBiliProxy := e.localURLCheck != nil && e.localURLCheck(rawAudio)
	if rawAudio != "" && !isOwnBiliProxy {
		return []string{rawAudio}, track.CID, nil
	}
	if isValidBVID(strings.TrimSpace(track.BVID)) && e.bili != nil {
		return e.bili.resolveAudioStreamURLs(ctx, strings.TrimSpace(track.BVID), track.CID)
	}
	if rawAudio != "" {
		return []string{rawAudio}, track.CID, nil
	}
	return nil, 0, errors.New("曲目缺少可播放的音频源地址")
}

func (e *audioEngine) downloadAndOpenWithFailover(ctx context.Context, candidates []string) (*audio.Player, *tempAudioFile, error) {
	if err := os.MkdirAll(e.tempDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("准备音频缓存目录失败: %w", err)
	}

	var lastErr error
	for _, streamURL := range candidates {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		tf, dlErr := e.downloadSingleCandidate(ctx, streamURL)
		if dlErr != nil {
			lastErr = dlErr
			continue
		}
		player, openErr := audio.OpenStream(tf)
		if openErr != nil {
			_ = tf.Close()
			lastErr = fmt.Errorf("解码音频流失败: %w", openErr)
			continue
		}
		return player, tf, nil
	}

	if lastErr == nil {
		lastErr = errors.New("未找到可用的音频流")
	}
	return nil, nil, lastErr
}

func (e *audioEngine) downloadSingleCandidate(ctx context.Context, streamURL string) (*tempAudioFile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return nil, err
	}
	setBiliHeaders(req)

	resp, err := e.bili.clientForAudioURL(streamURL).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("音频流返回状态 %d", resp.StatusCode)
	}
	if resp.ContentLength > maxAudioStreamBytes {
		return nil, errors.New("音频体积超出安全上限")
	}

	f, err := os.CreateTemp(e.tempDir, "bili-audio-*.tmp")
	if err != nil {
		return nil, err
	}
	tf := &tempAudioFile{
		file: f,
		path: f.Name(),
	}

	written, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxAudioStreamBytes+1))
	if copyErr != nil {
		_ = tf.Close()
		return nil, copyErr
	}
	if written == 0 || written > maxAudioStreamBytes {
		_ = tf.Close()
		return nil, errors.New("音频流内容为空或超出上限")
	}
	// Guard against premature upstream TCP disconnects pretending to be a finished short stream.
	if resp.ContentLength > 0 && written < resp.ContentLength {
		_ = tf.Close()
		return nil, fmt.Errorf("音频流中途断流 (%d/%d bytes)", written, resp.ContentLength)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = tf.Close()
		return nil, err
	}
	return tf, nil
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
