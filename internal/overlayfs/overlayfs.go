// Package overlayfs provides a layered filesystem where higher-priority
// layers shadow lower ones. It implements io/fs.FS, fs.ReadFileFS,
// fs.ReadDirFS, and fs.StatFS.
//
// BlogFlow uses this to enable progressive customization: the binary
// ships with embedded defaults, and users can override any file by
// placing it in an external directory.
//
// Layer resolution order (highest priority first):
//  1. Theme layer   — /data/theme/   (custom theme templates, CSS)
//  2. Content layer — /data/content/ (markdown posts, pages, media)
//  3. Config layer  — /data/config/  (site.yaml, navigation.yaml)
//  4. Defaults layer — embed.FS      (compiled-in defaults)
package overlayfs

import (
	"container/list"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// negCacheShardCount spreads exact-LRU bookkeeping across independent locks.
// Sixteen shards keeps hot-path contention low without making invalidation,
// which is infrequent and locks all shards, unnecessarily expensive.
const negCacheShardCount = 16

type negCacheTestHook func()

var (
	// negCacheAfterLayerSnapshotHook is a deterministic test synchronization
	// point. It is nil in production, so the hot path only pays an atomic load
	// and nil check.
	negCacheAfterLayerSnapshotHook atomic.Pointer[negCacheTestHook]
	// negCacheInvalidationLockedHook is a deterministic test synchronization
	// point after invalidation has acquired all shard locks. It is nil in
	// production and exists only to make race regressions reproducible.
	negCacheInvalidationLockedHook atomic.Pointer[negCacheTestHook]
)

// layerMeta stores resolved root paths for disk-backed layers.
// Used for symlink escape detection on non-Linux platforms.
type layerMeta struct {
	rootPath string // empty for non-disk layers (embed.FS, MapFS)
	isDisk   bool
}

// OverlayFS is a layered filesystem where higher-priority layers
// shadow lower ones. It implements fs.FS, fs.StatFS, fs.ReadFileFS,
// and fs.ReadDirFS.
type OverlayFS struct {
	layers     []fs.FS
	layerNames []string
	layerMeta  []layerMeta

	mu sync.RWMutex // protects layers slice during hot-reload

	// Negative cache: tracks paths confirmed absent from upper layers.
	negCacheShards [negCacheShardCount]negCacheShard
	// negCacheGen is bumped on every invalidation. Stores captured under an
	// older generation are dropped so stale misses cannot be resurrected after
	// a layer changes.
	negCacheGen  atomic.Uint64
	negCacheSize atomic.Int64

	// maxNegCacheEntries bounds the negative cache size. At capacity,
	// inserting a new entry evicts the least-recently-used entry in that
	// entry's shard. This is an approximate, not global, LRU under key skew.
	maxNegCacheEntries int

	// metrics is nil when WithMetrics is not used (zero overhead).
	metrics *overlayMetrics
}

type negCacheShard struct {
	mu  sync.Mutex
	m   map[string]*list.Element // map path to *negCacheListEntry in lru
	lru *list.List
}

type negCacheEntry struct {
	// firstCandidateLayer is the index of the first layer that may
	// contain this path. Layers [0, firstCandidateLayer) are known
	// misses and skipped on subsequent lookups.
	firstCandidateLayer int
}

type negCacheListEntry struct {
	key   string
	value negCacheEntry
}

// Resolution describes which layer served a file.
//
// Security: Resolution contains internal filesystem topology information.
// It MUST NOT be included in HTTP responses, error messages shown to end
// users, or any other externally visible output. It is intended for
// server-side observability only (structured logging, OpenTelemetry spans).
type Resolution struct {
	// Path is the fs.FS-clean path that was resolved.
	Path string `json:"-"`

	// LayerIndex is the zero-based index of the layer that served the file.
	LayerIndex int `json:"-"`

	// LayerName is the human-readable name of the layer (e.g. "theme", "defaults").
	LayerName string `json:"-"`
}

// NewOverlayFS creates a new overlay with the given layers.
// Layers are in priority order: layers[0] is checked first.
// Nil layers are silently skipped.
func NewOverlayFS(layers ...fs.FS) *OverlayFS {
	var filtered []fs.FS
	var filteredNames []string
	for i, l := range layers {
		if l != nil {
			filtered = append(filtered, l)
			filteredNames = append(filteredNames, fmt.Sprintf("layer-%d", i))
		}
	}
	return &OverlayFS{
		layers:             filtered,
		layerNames:         filteredNames,
		layerMeta:          make([]layerMeta, len(filtered)),
		maxNegCacheEntries: 100_000,
	}
}

// WithOptions applies functional options to the OverlayFS.
// This is used with options like WithMetrics.
func (o *OverlayFS) WithOptions(opts ...Option) (*OverlayFS, error) {
	for _, opt := range opts {
		if err := opt(o); err != nil {
			return nil, fmt.Errorf("overlayfs: apply option: %w", err)
		}
	}
	return o, nil
}

// WithLayerNames sets human-readable names for the overlay layers.
// Names correspond positionally to the non-nil layers passed to NewOverlayFS.
// If fewer names than layers are provided, remaining layers keep their
// default "layer-N" names.
func (o *OverlayFS) WithLayerNames(names []string) *OverlayFS {
	for i, n := range names {
		if i < len(o.layerNames) {
			o.layerNames[i] = n
		}
	}
	return o
}

// NewFromPaths constructs the standard 4-layer BlogFlow overlay.
// Empty path strings cause that layer to be omitted.
// The defaults embed.FS is always included as the lowest layer.
// The defaults parameter should already have its prefix stripped via fs.Sub.
func NewFromPaths(themePath, contentPath, configPath string, defaults fs.FS) (*OverlayFS, error) {
	if !goVersionAtLeast(1, 22) {
		panic(fmt.Sprintf("blogflow: Go 1.22+ required for os.DirFS symlink hardening, got %s", runtime.Version()))
	}

	var layers []fs.FS
	var names []string
	var resolvedPaths []string

	paths := []struct {
		path string
		name string
	}{
		{themePath, "theme"},
		{contentPath, "content"},
		{configPath, "config"},
	}

	for _, p := range paths {
		if p.path == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(p.path)
		if err != nil {
			return nil, fmt.Errorf("overlayfs: resolve %s path %q: %w", p.name, p.path, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("overlayfs: stat %s path %q: %w", p.name, resolved, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("overlayfs: %s path %q is not a directory", p.name, resolved)
		}
		layers = append(layers, os.DirFS(resolved))
		names = append(names, p.name)
		resolvedPaths = append(resolvedPaths, resolved)
	}

	if defaults != nil {
		layers = append(layers, defaults)
		names = append(names, "defaults")
	}

	ofs := NewOverlayFS(layers...).WithLayerNames(names)
	for i, rp := range resolvedPaths {
		if i < len(ofs.layerMeta) {
			ofs.layerMeta[i] = layerMeta{rootPath: rp, isDisk: true}
		}
	}
	return ofs, nil
}

// NewFromEmbed is a convenience constructor for embedding defaults from an embed.FS.
// It strips the given prefix using fs.Sub.
func NewFromEmbed(defaults embed.FS, prefix string) (*OverlayFS, error) {
	sub, err := fs.Sub(defaults, prefix)
	if err != nil {
		return nil, fmt.Errorf("overlayfs: fs.Sub(%q): %w", prefix, err)
	}
	return NewOverlayFS(sub).WithLayerNames([]string{"defaults"}), nil
}

// Open implements fs.FS. Returns the file from the highest-priority
// layer that contains it, or fs.ErrNotExist if no layer has it.
// Only fs.ErrNotExist triggers fallthrough; other errors (EACCES, EIO)
// are returned immediately.
func (o *OverlayFS) Open(name string) (fs.File, error) { return o.open(name, nil, true) }

// open is Open with an optional resolved-path policy. allow is called with the
// path name resolves to inside the layer that serves it, slash-separated and
// relative to that layer's root; false refuses the name with fs.ErrPermission.
// A nil allow is the historical behaviour exactly, and is what every caller
// outside PublicSub uses.
//
// The policy is decided from the same layer snapshot and the same open that
// produced the handle, so the layer that is checked is the layer that is served:
// there is no second lookup that could pick a different layer. A refusal closes
// the handle and never falls through to a lower layer.
//
// remember false resolves the name in the same way but records nothing in the
// negative cache, so a reader that must not change what a later request sees (the
// static scan) leaves the cache alone. The lookup still happens: a reader sees the
// same layer that a request before it would get.
func (o *OverlayFS) open(name string, allow func(rel string) bool, remember bool) (fs.File, error) {
	if !fs.ValidPath(name) {
		if o.metrics != nil {
			o.metrics.pathRejected.WithLabelValues(classifyInvalidPath(name)).Inc()
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	// Refuse VCS metadata and the reserved namespace by name before any layer
	// lookup, so every operation answers ErrPermission whatever the layer's
	// case sensitivity.
	if hasDeniedComponent(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}

	var start time.Time
	if o.metrics != nil {
		start = time.Now()
	}

	o.mu.RLock()
	layers := make([]fs.FS, len(o.layers))
	copy(layers, o.layers)
	negCacheGen := o.negCacheGen.Load()
	o.mu.RUnlock()
	runNegCacheAfterLayerSnapshotHook()

	startLayer := 0
	negCacheHit := false
	cachedFirstCandidateLayer := -1
	if entry, ok := o.negCacheLookup(name); ok {
		negCacheHit = true
		cachedFirstCandidateLayer = entry.firstCandidateLayer
		if entry.firstCandidateLayer < len(layers) {
			startLayer = entry.firstCandidateLayer
			if o.metrics != nil {
				o.metrics.negCacheHit.Inc()
			}
		}
	}

	for i := startLayer; i < len(layers); i++ {
		if allow != nil && i < len(o.layerMeta) && o.layerMeta[i].isDisk {
			// Opening a named pipe blocks until a writer appears, and a device can
			// block or stream forever. Refuse anything that is neither a directory
			// nor a regular file before opening it; errors are left for Open to
			// report. fs.Stat follows a link, so a link to a pipe is refused too.
			if info, statErr := fs.Stat(layers[i], name); statErr == nil &&
				!info.IsDir() && !info.Mode().IsRegular() {
				return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
			}
		}
		f, err := layers[i].Open(name)
		if err == nil {
			// S1: refuse a symlink escape; with allow set, also apply the
			// caller's policy to the path resolved in this layer. Both are
			// decided here, after this layer's own open.
			if checkErr := o.checkLayer(i, name, allow, false); checkErr != nil {
				_ = f.Close()
				return nil, checkErr
			}
			// Cache: record that layers [0, i) don't have this path
			if remember && i > 0 && (!negCacheHit || i != cachedFirstCandidateLayer) {
				o.negCacheStoreWithGeneration(name, negCacheEntry{firstCandidateLayer: i}, negCacheGen)
			}
			if o.metrics != nil {
				o.metrics.resolveDuration.WithLabelValues("open").Observe(time.Since(start).Seconds())
				o.metrics.layerHitTotal.WithLabelValues(o.layerName(i)).Inc()
			}
			if i < len(o.layerMeta) && o.layerMeta[i].isDisk {
				return hideDeniedInDir(f), nil
			}
			return f, nil
		}
		if !isNotExist(err) {
			if allow != nil {
				// The policy still decides a refused name when this layer answered
				// with another error: a link to an unreadable hidden file must
				// answer like a link to a readable one. Only a refusal replaces the
				// layer's error; a fault is the layer's to report.
				if checkErr := o.checkLayer(i, name, allow, true); checkErr != nil && IsRefusal(checkErr) {
					return nil, checkErr
				}
			}
			return nil, err // EACCES, EIO — propagate immediately
		}
	}

	if o.metrics != nil {
		o.metrics.resolveDuration.WithLabelValues("open").Observe(time.Since(start).Seconds())
		o.metrics.missTotal.Inc()
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

// ReadFile implements fs.ReadFileFS. Reads the entire file from the
// highest-priority layer that contains it.
func (o *OverlayFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		if o.metrics != nil {
			o.metrics.pathRejected.WithLabelValues(classifyInvalidPath(name)).Inc()
		}
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrInvalid}
	}
	// Refuse VCS metadata and the reserved namespace by name before any layer
	// lookup, so every operation answers ErrPermission whatever the layer's
	// case sensitivity.
	if hasDeniedComponent(name) {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrPermission}
	}

	var start time.Time
	if o.metrics != nil {
		start = time.Now()
	}

	o.mu.RLock()
	layers := make([]fs.FS, len(o.layers))
	copy(layers, o.layers)
	negCacheGen := o.negCacheGen.Load()
	o.mu.RUnlock()
	runNegCacheAfterLayerSnapshotHook()

	startLayer := 0
	negCacheHit := false
	cachedFirstCandidateLayer := -1
	if entry, ok := o.negCacheLookup(name); ok {
		negCacheHit = true
		cachedFirstCandidateLayer = entry.firstCandidateLayer
		if entry.firstCandidateLayer < len(layers) {
			startLayer = entry.firstCandidateLayer
			if o.metrics != nil {
				o.metrics.negCacheHit.Inc()
			}
		}
	}

	for i := startLayer; i < len(layers); i++ {
		f, err := layers[i].Open(name)
		if err == nil {
			// S1: Check symlink escape for disk layers.
			if i < len(o.layerMeta) && o.layerMeta[i].isDisk {
				if symlinkErr := checkSymlinkSafe(o.layerMeta[i].rootPath, name); symlinkErr != nil {
					_ = f.Close()
					return nil, symlinkErr
				}
			}
			// Always bound the payload read. Stat is advisory for mutable or
			// synthetic filesystems, and fs.ReadFileFS may allocate the whole file.
			data, readErr := readAll(f)
			_ = f.Close()
			if readErr != nil {
				return nil, readErr
			}
			o.recordReadFileHit(name, i, negCacheHit, cachedFirstCandidateLayer, negCacheGen, start)
			return data, nil
		}
		if !isNotExist(err) {
			return nil, err
		}
	}

	if o.metrics != nil {
		o.metrics.resolveDuration.WithLabelValues("readfile").Observe(time.Since(start).Seconds())
		o.metrics.missTotal.Inc()
	}
	return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrNotExist}
}

func (o *OverlayFS) recordReadFileHit(name string, layer int, negCacheHit bool, cachedFirstCandidateLayer int, negCacheGen uint64, start time.Time) {
	if layer > 0 && (!negCacheHit || layer != cachedFirstCandidateLayer) {
		o.negCacheStoreWithGeneration(name, negCacheEntry{firstCandidateLayer: layer}, negCacheGen)
	}
	if o.metrics != nil {
		o.metrics.resolveDuration.WithLabelValues("readfile").Observe(time.Since(start).Seconds())
		o.metrics.layerHitTotal.WithLabelValues(o.layerName(layer)).Inc()
	}
}

// ReadDir implements fs.ReadDirFS. Returns the UNION of directory
// entries across all layers. For duplicate names, the entry from the
// highest-priority layer wins. Entries are sorted by name.
func (o *OverlayFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		if o.metrics != nil {
			o.metrics.pathRejected.WithLabelValues(classifyInvalidPath(name)).Inc()
		}
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	// Refuse VCS metadata and the reserved namespace by name before any layer
	// lookup, so every operation answers ErrPermission whatever the layer's
	// case sensitivity.
	if hasDeniedComponent(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrPermission}
	}

	var start time.Time
	if o.metrics != nil {
		start = time.Now()
	}

	o.mu.RLock()
	layers := make([]fs.FS, len(o.layers))
	copy(layers, o.layers)
	o.mu.RUnlock()

	merged := make(map[string]fs.DirEntry)
	found := false

	for i := len(layers) - 1; i >= 0; i-- {
		// Same policy as Open: disk layers must not list a directory that
		// escapes the layer root or lies inside .git.
		if i < len(o.layerMeta) && o.layerMeta[i].isDisk {
			if err := checkSymlinkSafe(o.layerMeta[i].rootPath, name); err != nil {
				return nil, err
			}
		}
		entries, err := fs.ReadDir(layers[i], name)
		if err != nil {
			if isNotExist(err) {
				continue
			}
			return nil, err // EACCES, EIO — propagate
		}
		found = true
		for _, e := range entries {
			if isDeniedName(e.Name()) {
				continue // never advertise VCS metadata or the reserved namespace
			}
			merged[e.Name()] = e // higher-priority layers overwrite
		}
	}

	if !found {
		if o.metrics != nil {
			o.metrics.resolveDuration.WithLabelValues("readdir").Observe(time.Since(start).Seconds())
			o.metrics.missTotal.Inc()
		}
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}

	result := make([]fs.DirEntry, 0, len(merged))
	for _, e := range merged {
		result = append(result, e)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name() < result[j].Name()
	})

	if o.metrics != nil {
		o.metrics.resolveDuration.WithLabelValues("readdir").Observe(time.Since(start).Seconds())
	}
	return result, nil
}

// Stat implements fs.StatFS. Returns file info from the highest-priority
// layer that contains the path.
func (o *OverlayFS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		if o.metrics != nil {
			o.metrics.pathRejected.WithLabelValues(classifyInvalidPath(name)).Inc()
		}
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	// Refuse VCS metadata and the reserved namespace by name before any layer
	// lookup, so every operation answers ErrPermission whatever the layer's
	// case sensitivity.
	if hasDeniedComponent(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrPermission}
	}

	var start time.Time
	if o.metrics != nil {
		start = time.Now()
	}

	o.mu.RLock()
	layers := make([]fs.FS, len(o.layers))
	copy(layers, o.layers)
	negCacheGen := o.negCacheGen.Load()
	o.mu.RUnlock()
	runNegCacheAfterLayerSnapshotHook()

	startLayer := 0
	negCacheHit := false
	cachedFirstCandidateLayer := -1
	if entry, ok := o.negCacheLookup(name); ok {
		negCacheHit = true
		cachedFirstCandidateLayer = entry.firstCandidateLayer
		if entry.firstCandidateLayer < len(layers) {
			startLayer = entry.firstCandidateLayer
			if o.metrics != nil {
				o.metrics.negCacheHit.Inc()
			}
		}
	}

	for i := startLayer; i < len(layers); i++ {
		if sfs, ok := layers[i].(fs.StatFS); ok {
			// S1: Check symlink escape for disk layers before stat
			if i < len(o.layerMeta) && o.layerMeta[i].isDisk {
				if symlinkErr := checkSymlinkSafe(o.layerMeta[i].rootPath, name); symlinkErr != nil {
					return nil, symlinkErr
				}
			}
			info, err := sfs.Stat(name)
			if err == nil {
				if i > 0 && (!negCacheHit || i != cachedFirstCandidateLayer) {
					o.negCacheStoreWithGeneration(name, negCacheEntry{firstCandidateLayer: i}, negCacheGen)
				}
				if o.metrics != nil {
					o.metrics.resolveDuration.WithLabelValues("stat").Observe(time.Since(start).Seconds())
					o.metrics.layerHitTotal.WithLabelValues(o.layerName(i)).Inc()
				}
				return info, nil
			}
			if !isNotExist(err) {
				return nil, err
			}
		} else {
			// Fallback: open and stat
			f, err := layers[i].Open(name)
			if err == nil {
				// S1: Check symlink escape for disk layers
				if i < len(o.layerMeta) && o.layerMeta[i].isDisk {
					if symlinkErr := checkSymlinkSafe(o.layerMeta[i].rootPath, name); symlinkErr != nil {
						_ = f.Close()
						return nil, symlinkErr
					}
				}
				info, statErr := f.Stat()
				_ = f.Close()
				if statErr == nil {
					if i > 0 && (!negCacheHit || i != cachedFirstCandidateLayer) {
						o.negCacheStoreWithGeneration(name, negCacheEntry{firstCandidateLayer: i}, negCacheGen)
					}
					if o.metrics != nil {
						o.metrics.resolveDuration.WithLabelValues("stat").Observe(time.Since(start).Seconds())
						o.metrics.layerHitTotal.WithLabelValues(o.layerName(i)).Inc()
					}
					return info, nil
				}
				return nil, statErr
			}
			if !isNotExist(err) {
				return nil, err
			}
		}
	}

	if o.metrics != nil {
		o.metrics.resolveDuration.WithLabelValues("stat").Observe(time.Since(start).Seconds())
		o.metrics.missTotal.Inc()
	}
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

// OpenFile opens a file and returns both the handle and its FileInfo
// from the same layer resolution. Prevents TOCTOU races between
// separate Stat() and Open() calls during concurrent layer updates.
func (o *OverlayFS) OpenFile(name string) (fs.File, fs.FileInfo, error) {
	f, err := o.Open(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func (o *OverlayFS) negCacheLookup(name string) (negCacheEntry, bool) {
	shard := o.negCacheShard(name)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	if shard.m == nil {
		return negCacheEntry{}, false
	}
	elem, ok := shard.m[name]
	if !ok {
		return negCacheEntry{}, false
	}
	shard.lru.MoveToFront(elem)
	return elem.Value.(negCacheListEntry).value, true
}

func (o *OverlayFS) negCacheStore(name string, entry negCacheEntry) {
	o.negCacheStoreWithGeneration(name, entry, o.negCacheGen.Load())
}

func (o *OverlayFS) negCacheStoreWithGeneration(name string, entry negCacheEntry, gen uint64) {
	if o.maxNegCacheEntries <= 0 {
		return
	}
	// Fast fail before taking the shard lock. This drops stores from resolves
	// that began before an invalidation changed the cache generation.
	if o.negCacheGen.Load() != gen {
		return
	}

	shard := o.negCacheShard(name)
	shard.mu.Lock()

	// Re-check under the shard lock so an invalidation that waited on this
	// shard cannot be followed by a stale store from the old generation.
	if o.negCacheGen.Load() != gen {
		shard.mu.Unlock()
		return
	}
	o.ensureNegCacheShardLocked(shard)

	if elem, ok := shard.m[name]; ok {
		elem.Value = negCacheListEntry{key: name, value: entry}
		shard.lru.MoveToFront(elem)
		shard.mu.Unlock()
		return
	}

	if shard.lru.Len() >= o.negCacheShardCapacity() {
		oldest := shard.lru.Back()
		if oldest != nil {
			oldestEntry := oldest.Value.(negCacheListEntry)
			o.removeNegCacheElementLocked(shard, oldestEntry.key, oldest)
		}
	}

	elem := shard.lru.PushFront(negCacheListEntry{key: name, value: entry})
	shard.m[name] = elem
	o.negCacheSize.Add(1)
	shard.mu.Unlock()
}

func (o *OverlayFS) removeNegCacheElementLocked(shard *negCacheShard, key string, elem *list.Element) {
	delete(shard.m, key)
	shard.lru.Remove(elem)
	o.negCacheSize.Add(-1)
}

func (o *OverlayFS) negCacheShard(name string) *negCacheShard {
	return &o.negCacheShards[negCacheShardIndex(name)]
}

func (o *OverlayFS) ensureNegCacheShardLocked(shard *negCacheShard) {
	if shard.m == nil {
		shard.m = make(map[string]*list.Element)
	}
	if shard.lru == nil {
		shard.lru = list.New()
	}
}

func (o *OverlayFS) negCacheShardCapacity() int {
	capacity := o.maxNegCacheEntries / negCacheShardCount
	if o.maxNegCacheEntries%negCacheShardCount != 0 {
		capacity++
	}
	if capacity < 1 {
		capacity = 1
	}
	return capacity
}

func (o *OverlayFS) negCacheLen() int64 {
	var total int64
	for i := range o.negCacheShards {
		shard := &o.negCacheShards[i]
		shard.mu.Lock()
		if shard.m != nil {
			total += int64(len(shard.m))
		}
		shard.mu.Unlock()
	}
	return total
}

func (o *OverlayFS) lockAllNegCacheShards() {
	for i := range o.negCacheShards {
		o.negCacheShards[i].mu.Lock()
	}
}

func (o *OverlayFS) unlockAllNegCacheShards() {
	for i := len(o.negCacheShards) - 1; i >= 0; i-- {
		o.negCacheShards[i].mu.Unlock()
	}
}

func negCacheShardIndex(name string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(name); i++ {
		h ^= uint32(name[i])
		h *= 16777619
	}
	return h % negCacheShardCount
}

// runNegCacheAfterLayerSnapshotHook is a no-op-in-production deterministic
// test sync point used to pause a resolver after it snapshots layers+generation.
func runNegCacheAfterLayerSnapshotHook() {
	if hook := negCacheAfterLayerSnapshotHook.Load(); hook != nil {
		(*hook)()
	}
}

// runNegCacheInvalidationLockedHook is a no-op-in-production deterministic
// test sync point used after an invalidation owns every cache shard lock.
func runNegCacheInvalidationLockedHook() {
	if hook := negCacheInvalidationLockedHook.Load(); hook != nil {
		(*hook)()
	}
}

// InvalidateLayer clears negative cache entries for a specific layer.
// Called when files within a layer change (e.g., file edit, new file).
func (o *OverlayFS) InvalidateLayer(layerIndex int) {
	o.lockAllNegCacheShards()
	defer o.unlockAllNegCacheShards()
	runNegCacheInvalidationLockedHook()

	for i := range o.negCacheShards {
		shard := &o.negCacheShards[i]
		if shard.m != nil {
			for key, elem := range shard.m {
				entry := elem.Value.(negCacheListEntry)
				if entry.value.firstCandidateLayer >= layerIndex {
					o.removeNegCacheElementLocked(shard, key, elem)
				}
			}
		}
	}
	o.negCacheGen.Add(1)
}

// InvalidateAll clears the entire negative cache.
func (o *OverlayFS) InvalidateAll() {
	o.lockAllNegCacheShards()
	defer o.unlockAllNegCacheShards()
	runNegCacheInvalidationLockedHook()

	for i := range o.negCacheShards {
		shard := &o.negCacheShards[i]
		shard.m = make(map[string]*list.Element)
		if shard.lru == nil {
			shard.lru = list.New()
		} else {
			shard.lru.Init()
		}
	}
	o.negCacheSize.Store(0)
	o.negCacheGen.Add(1)
}

// ReplaceLayer atomically replaces a layer's backing fs.FS and clears
// its negative cache entries. Used after git-sync symlink swaps where
// the base directory path has changed.
func (o *OverlayFS) ReplaceLayer(layerIndex int, newFS fs.FS) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	if layerIndex < 0 || layerIndex >= len(o.layers) {
		return fmt.Errorf("overlayfs: layer index %d out of range [0, %d)", layerIndex, len(o.layers))
	}
	o.layers[layerIndex] = newFS

	o.lockAllNegCacheShards()
	defer o.unlockAllNegCacheShards()
	runNegCacheInvalidationLockedHook()

	// Clear neg-cache entries that reference this or higher layers
	for i := range o.negCacheShards {
		shard := &o.negCacheShards[i]
		if shard.m != nil {
			for key, elem := range shard.m {
				entry := elem.Value.(negCacheListEntry)
				if entry.value.firstCandidateLayer >= layerIndex {
					o.removeNegCacheElementLocked(shard, key, elem)
				}
			}
		}
	}
	o.negCacheGen.Add(1)
	return nil
}

// LayerCount returns the number of active layers.
func (o *OverlayFS) LayerCount() int {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return len(o.layers)
}

// Resolve returns metadata about which layer would serve the given path.
//
// Security: the returned Resolution MUST NOT appear in HTTP responses.
// It is intended for server-side observability (logging, OTel spans).
func (o *OverlayFS) Resolve(name string) (Resolution, error) {
	r, err := o.resolveInfo(name)
	if err != nil {
		return Resolution{}, err
	}
	return *r, nil
}

// resolveInfo returns metadata about where a path resolves to.
// Internal only — must NOT appear in HTTP responses.
func (o *OverlayFS) resolveInfo(name string) (*Resolution, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "resolve", Path: name, Err: fs.ErrInvalid}
	}
	if hasDeniedComponent(name) {
		return nil, &fs.PathError{Op: "resolve", Path: name, Err: fs.ErrPermission}
	}

	o.mu.RLock()
	layers := make([]fs.FS, len(o.layers))
	copy(layers, o.layers)
	names := make([]string, len(o.layerNames))
	copy(names, o.layerNames)
	o.mu.RUnlock()

	for i := 0; i < len(layers); i++ {
		f, err := layers[i].Open(name)
		if err == nil {
			// S1: Check symlink escape for disk layers
			if i < len(o.layerMeta) && o.layerMeta[i].isDisk {
				if symlinkErr := checkSymlinkSafe(o.layerMeta[i].rootPath, name); symlinkErr != nil {
					_ = f.Close()
					return nil, symlinkErr
				}
			}
			_ = f.Close()
			layerName := fmt.Sprintf("layer-%d", i)
			if i < len(names) {
				layerName = names[i]
			}
			return &Resolution{
				Path:       name,
				LayerIndex: i,
				LayerName:  layerName,
			}, nil
		}
		if !isNotExist(err) {
			return nil, err
		}
	}
	return nil, &fs.PathError{Op: "resolve", Path: name, Err: fs.ErrNotExist}
}

// layerName returns the name for layer at index i.
func (o *OverlayFS) layerName(i int) string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if i < len(o.layerNames) {
		return o.layerNames[i]
	}
	return fmt.Sprintf("layer-%d", i)
}

// isNotExist checks if an error indicates the file does not exist.
func isNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

// maxReadSize is the maximum file size readAll will read.
// Files exceeding this limit return an error.
const maxReadSize = 64 * 1024 * 1024 // 64 MiB

// readAll reads all bytes from an fs.File, bounded by maxReadSize.
func readAll(f fs.File) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, maxReadSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReadSize {
		return nil, fmt.Errorf("overlayfs: file exceeds maximum read size of %d bytes", maxReadSize)
	}
	return data, nil
}

// checkSymlinkSafe verifies the opened path hasn't escaped the layer root
// via symlink. This is defense-in-depth for platforms without openat2/RESOLVE_BENEATH.
//
// It also refuses any path that is, or resolves to, something inside a .git
// directory. Content layers are git clones, and .git/config can hold the
// remote URL; a symlink committed to the content repo (e.g.
// static/x -> ../.git/config) must not be able to publish it.
//
// A path this layer does not have is not a symlink problem, so the caller may
// still fall through to a lower layer; that part of the contract is unchanged.
func checkSymlinkSafe(root, name string) error {
	if root == "" {
		return nil // non-disk layer, skip check
	}
	_, err := resolveInLayer(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// resolveInLayer resolves name inside the layer rooted at root and returns the
// slash-separated path relative to root. A denied component is refused with
// fs.ErrPermission and a path that resolves outside root with fs.ErrInvalid;
// errors from the resolution itself are returned unchanged.
func resolveInLayer(root, name string) (string, error) {
	if hasDeniedComponent(name) {
		return "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	fullPath := filepath.Join(root, filepath.FromSlash(name))
	resolved, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return "", err
	}
	// Verify the resolved path is still under root
	if !strings.HasPrefix(resolved, root+string(filepath.Separator)) && resolved != root {
		return "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	rel, relErr := filepath.Rel(root, resolved)
	if relErr != nil {
		return "", relErr
	}
	relSlash := filepath.ToSlash(rel)
	if hasDeniedComponent(relSlash) {
		return "", &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return relSlash, nil
}

// checkLayer applies the rules of layer i to name. With allow nil it is
// checkSymlinkSafe, unchanged: the historical contract every other reader relies
// on. With allow set the path is resolved once inside this layer and the policy
// decides. Resolution failures are closed rather than ignored, and a permission
// error while resolving is a refusal, so a refused name answers the same whether
// or not the file it points at happens to be readable.
func (o *OverlayFS) checkLayer(i int, name string, allow func(rel string) bool, openFailed bool) error {
	root := ""
	if i < len(o.layerMeta) && o.layerMeta[i].isDisk {
		root = o.layerMeta[i].rootPath
	}
	if allow == nil {
		return checkSymlinkSafe(root, name)
	}
	rel := name // a non-disk layer has no links to resolve
	if root != "" {
		resolved, err := resolveInLayer(root, name)
		if err != nil {
			if !isHostPermissionErr(err) {
				return err // already a refusal, or the filesystem's own error
			}
			// A permission error while resolving is the host's own error only when
			// the request path names no link, the walk stopped on an unreadable
			// directory, and policy allows the requested name. Every other outcome
			// is a refusal: a hidden request name stays a 404, and an error after a
			// successful open stays a refusal.
			if openFailed && allow(name) && blockedByHost(root, name) {
				return err // the caller keeps the original Open error
			}
			return &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
		}
		rel = resolved
	}
	if !allow(rel) {
		return &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return nil
}

// hideDeniedInDir wraps an opened directory so its ReadDir omits the names the
// overlay never publishes (.git and the reserved namespace), as
// OverlayFS.ReadDir does. Callers such as http.FileServerFS list a directory
// through the handle Open returns, not through ReadDir. Regular files are
// returned unchanged so they keep io.Seeker and friends.
func hideDeniedInDir(f fs.File) fs.File {
	d, ok := f.(fs.ReadDirFile)
	if !ok {
		return f
	}
	if info, err := f.Stat(); err != nil || !info.IsDir() {
		return f
	}
	return deniedHidingDir{d}
}

type deniedHidingDir struct{ fs.ReadDirFile }

func (d deniedHidingDir) ReadDir(n int) ([]fs.DirEntry, error) {
	for {
		entries, err := d.ReadDirFile.ReadDir(n)
		kept := entries[:0]
		for _, e := range entries {
			if !isDeniedName(e.Name()) {
				kept = append(kept, e)
			}
		}
		// With n > 0 an empty result must carry an error; read on if the
		// only entries in this batch were .git.
		if n <= 0 || len(kept) > 0 || err != nil {
			return kept, err
		}
	}
}

// ReservedPrefix is the namespace the engine reserves inside every layer for its
// own files and directories. Nothing under it is served, listed, stat'ed or
// resolved, on any layer, exactly like .git: gitops keeps its re-clone staging
// and holding directories here, and those can hold content the repository no
// longer contains (a parked checkout of files deleted upstream for a takedown or
// an erasure). A content repo must not commit paths under this prefix.
const ReservedPrefix = ".blogflow-"

// hasDeniedComponent reports whether any element of the slash-separated path is
// one the overlay never publishes: ".git" (case-insensitive, for
// case-insensitive filesystems) or an element inside the reserved namespace.
// Widening this one predicate is what applies the reserved namespace at every
// site that already refuses .git.
func hasDeniedComponent(name string) bool {
	for _, elem := range strings.Split(name, "/") {
		if isDeniedName(elem) {
			return true
		}
	}
	return false
}

// IsDeniedEntryName reports whether a single path element is one the overlay
// never publishes: ".git" (case-insensitive) or an element inside the reserved
// ".blogflow-" namespace. Callers that walk a layer use it to skip the entries a
// request can never reach.
func IsDeniedEntryName(name string) bool { return isDeniedName(name) }

// isDeniedName reports whether a single path element must not be published.
func isDeniedName(name string) bool {
	if strings.EqualFold(name, ".git") {
		return true
	}
	if len(name) < len(ReservedPrefix) {
		return false
	}
	return strings.EqualFold(name[:len(ReservedPrefix)], ReservedPrefix)
}

// goVersionAtLeast checks if the runtime Go version is at least major.minor.
func goVersionAtLeast(major, minor int) bool {
	v := runtime.Version()
	v = strings.TrimPrefix(v, "go")
	// Handle versions like "1.22.1" or "1.22"
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return false
	}
	var maj, min int
	if _, err := fmt.Sscan(parts[0], &maj); err != nil {
		return false
	}
	if _, err := fmt.Sscan(parts[1], &min); err != nil {
		return false
	}
	return maj > major || (maj == major && min >= minor)
}

// Compile-time interface checks.
var (
	_ fs.FS         = (*OverlayFS)(nil)
	_ fs.ReadFileFS = (*OverlayFS)(nil)
	_ fs.ReadDirFS  = (*OverlayFS)(nil)
	_ fs.StatFS     = (*OverlayFS)(nil)
)
