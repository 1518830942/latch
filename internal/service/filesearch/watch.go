package filesearch

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

const (
	// WatchOpUpsert indicates a file or directory was created, modified, or moved into place.
	WatchOpUpsert = "upsert"
	// WatchOpRemove indicates a file or directory was deleted or moved away.
	WatchOpRemove = "remove"

	defaultMyGoWatchMaxEntries = 500000
	defaultMyGoWatchDebounce   = 60 * time.Millisecond
	defaultMyGoWatchMaxDelay   = 400 * time.Millisecond
)

// WatchEvent represents an incremental filesystem notification for a single path.
type WatchEvent struct {
	Op   string `json:"op"`
	Path string `json:"path"`
}

// Watcher observes recursive filesystem changes under a root directory.
type Watcher interface {
	Watch(root string, onEvent func(WatchEvent)) (stop func(), err error)
}

// MyGoWatcher adapts mygo.WatchFiles to Watcher while safely guarding headless/pre-ready states.
type MyGoWatcher struct {
	// Ignore optionally filters relative slash-separated paths so excluded trees
	// (such as .git and node_modules) are never opened or enrolled by the OS watcher.
	Ignore func(root, relSlash string, isDir bool) bool
}

// NewMyGoWatcher constructs a ready-to-use MyGoWatcher.
func NewMyGoWatcher() *MyGoWatcher {
	return &MyGoWatcher{}
}

// IsReady reports whether the underlying MyGo runtime loop is ready to host native file watches.
func (w *MyGoWatcher) IsReady() bool {
	return mygo.App.IsReady()
}

// Watch starts a recursive MyGo file watcher when mygo.App.IsReady() is true.
// When the MyGo application event loop is not running (e.g. before WhenReady or in headless tests),
// it safely returns a no-op stop function without blocking or panicking.
func (w *MyGoWatcher) Watch(root string, onEvent func(WatchEvent)) (stop func(), err error) {
	if !mygo.App.IsReady() {
		return func() {}, nil
	}
	if onEvent == nil {
		onEvent = func(WatchEvent) {}
	}

	cleanRoot := filepath.Clean(root)
	ctx, cancel := context.WithCancel(context.Background())

	var ignoreFn func(relPath string, isDir bool) bool
	if w != nil && w.Ignore != nil {
		ig := w.Ignore
		ignoreFn = func(relPath string, isDir bool) bool {
			if relPath == "" || relPath == "." {
				return false
			}
			return ig(cleanRoot, relPath, isDir)
		}
	}

	watchOpts := mygo.FileWatchOptions{
		Recursive:  true,
		Ignore:     ignoreFn,
		Debounce:   defaultMyGoWatchDebounce,
		MaxDelay:   defaultMyGoWatchMaxDelay,
		MaxEntries: defaultMyGoWatchMaxEntries,
	}

	fw, err := mygo.WatchFiles(ctx, cleanRoot, watchOpts)
	if errors.Is(err, mygo.ErrWatchLimit) {
		watchOpts.HintsOnly = true
		fw, err = mygo.WatchFiles(ctx, cleanRoot, watchOpts)
	}
	if err != nil {
		cancel()
		return nil, err
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			evs, nextErr := fw.Next(ctx)
			for _, ev := range evs {
				dispatchMyGoFileEvent(cleanRoot, ev, onEvent)
			}
			if nextErr != nil {
				return
			}
		}
	}()

	var once sync.Once
	stopFn := func() {
		once.Do(func() {
			cancel()
			_ = fw.Close()
			<-fw.Done()
			wg.Wait()
		})
	}
	return stopFn, nil
}

func dispatchMyGoFileEvent(cleanRoot string, ev mygo.FileEvent, onEvent func(WatchEvent)) {
	switch ev.Op {
	case mygo.FileCreate, mygo.FileWrite, mygo.FileHint:
		onEvent(WatchEvent{
			Op:   WatchOpUpsert,
			Path: joinWatchEventPath(cleanRoot, ev.Path),
		})
	case mygo.FileRemove:
		onEvent(WatchEvent{
			Op:   WatchOpRemove,
			Path: joinWatchEventPath(cleanRoot, ev.Path),
		})
	case mygo.FileRename:
		if ev.OldPath != "" {
			onEvent(WatchEvent{
				Op:   WatchOpRemove,
				Path: joinWatchEventPath(cleanRoot, ev.OldPath),
			})
		}
		onEvent(WatchEvent{
			Op:   WatchOpUpsert,
			Path: joinWatchEventPath(cleanRoot, ev.Path),
		})
	}
}

func joinWatchEventPath(cleanRoot, relSlash string) string {
	if relSlash == "" || relSlash == "." {
		return cleanRoot
	}
	return filepath.Join(cleanRoot, filepath.FromSlash(relSlash))
}
