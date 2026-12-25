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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// relinkBuiltHook is a test synchronization point in RelinkLayer, between
// building the new value and installing it. It is nil in production.
var relinkBuiltHook atomic.Pointer[relinkBuiltHookFunc]

// relinkBuiltHookFunc is the type of relinkBuiltHook.
type relinkBuiltHookFunc func()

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

// OverlayFS is a layered filesystem where higher-priority layers
// shadow lower ones. It implements fs.FS, fs.StatFS, fs.ReadFileFS,
// and fs.ReadDirFS.
type OverlayFS struct {
	layers     []fs.FS
	layerNames []string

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
	var layers []fs.FS
	var names []string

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
		layer, err := newDiskLayer(p.path)
		if err != nil {
			return nil, fmt.Errorf("overlayfs: %s path %q: %w", p.name, p.path, err)
		}
		layers = append(layers, layer)
		names = append(names, p.name)
	}

	if defaults != nil {
		layers = append(layers, defaults)
		names = append(names, "defaults")
	}

	return NewOverlayFS(layers...).WithLayerNames(names), nil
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
// A nil allow means that there is no such policy; every caller outside PublicSub
// passes nil.
//
// A directory layer decides the policy inside its own walk, before it opens the
// file, so the path that is checked is the path that is served and there is no
// second lookup that could pick a different layer. A layer that is not a
// directory layer has no links to resolve, so only the requested path is
// available to the policy. A refusal never falls through to a lower layer.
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
		f, err := openInLayer(layers[i], name, allow)
		if err == nil {
			// Cache: record that layers [0, i) don't have this path
			if remember && i > 0 && (!negCacheHit || i != cachedFirstCandidateLayer) {
				o.negCacheStoreWithGeneration(name, negCacheEntry{firstCandidateLayer: i}, negCacheGen)
			}
			if o.metrics != nil {
				o.metrics.resolveDuration.WithLabelValues("open").Observe(time.Since(start).Seconds())
				o.metrics.layerHitTotal.WithLabelValues(o.layerName(i)).Inc()
			}
			// The VCS-metadata and reserved-namespace rule is a policy of the
			// overlay, not of one kind of layer, so it applies to directory
			// handles from every layer.
			return hideDeniedInDir(f), nil
		}
		if !isNotExist(err) {
			return nil, err // EACCES, EIO, a refusal, or a tree that would not hold still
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
		f, err := openInLayer(layers[i], name, nil)
		if err == nil {
			// Always bound the payload read. Stat is advisory for mutable or
			// synthetic filesystems, and fs.ReadFileFS may allocate the whole file.
			data, readErr := readAll(f)
			_ = f.Close()
			if readErr != nil {
				return nil, pathError("readfile", name, readErr)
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
			f, err := openInLayer(layers[i], name, nil)
			if err == nil {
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

// ReplaceLayer atomically replaces the fs.FS of a layer that is not a
// directory layer, and clears the negative cache entries that the change can
// make wrong. For a directory layer it returns an error and changes nothing:
// the new fs.FS would not have the layer's rules for links, .git and the
// reserved namespace. RelinkLayer is the way to change a directory layer.
func (o *OverlayFS) ReplaceLayer(layerIndex int, newFS fs.FS) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	if layerIndex < 0 || layerIndex >= len(o.layers) {
		return fmt.Errorf("overlayfs: layer index %d out of range [0, %d)", layerIndex, len(o.layers))
	}
	if _, isDisk := o.layers[layerIndex].(*diskLayer); isDisk {
		// A directory layer carries the rules for links, .git and the reserved
		// namespace; a replacement fs.FS would not have them.
		return fmt.Errorf("overlayfs: layer %d (%s) is a directory layer and cannot be replaced", layerIndex, o.layerNameLocked(layerIndex))
	}
	o.installLayerLocked(layerIndex, newFS)
	return nil
}

// installLayerLocked makes next the value of the layer at index and clears the
// negative cache entries that the change can make wrong. Callers hold the write
// lock, so a reader sees the new value and the cleared cache together.
func (o *OverlayFS) installLayerLocked(layerIndex int, next fs.FS) {
	o.layers[layerIndex] = next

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
}

// RelinkLayer points the named directory layer at the directory that its
// configured path leads to now. dir is the directory that the layer uses after
// the call, and changed reports whether it is a new one.
//
// Nothing changes if the path still leads to the same directory, or if the
// first directory contains no full commit hash that is absent from the
// configured path. Otherwise, another directory is accepted only if it differs
// from the first one in exactly one path element: the last such hash, replaced
// by another full commit hash. The first directory is the one that the path led
// to when the layer was made, however many relinks came after it.
//
// The new layer has the same rules for links, .git and the reserved namespace.
// The negative cache entries that the change can make wrong are cleared in the
// same step.
//
// On an error the layer keeps its directory, and the other results have no
// meaning. The error does not name the target. An unknown name and a layer that
// is not a directory layer are errors.
func (o *OverlayFS) RelinkLayer(name string) (dir string, changed bool, err error) {
	o.mu.RLock()
	index := -1
	var current *diskLayer
	for i, layer := range o.layers {
		if o.layerNameLocked(i) == name {
			index = i
			current, _ = layer.(*diskLayer)
			break
		}
	}
	o.mu.RUnlock()
	if index < 0 {
		return "", false, fmt.Errorf("overlayfs: no layer named %q", name)
	}
	if current == nil {
		return "", false, fmt.Errorf("overlayfs: layer %q is not a directory layer", name)
	}

	next, err := current.relink()
	if err != nil {
		return "", false, err
	}
	// A test acts between building the value and installing it; nothing in
	// production sets this.
	if hook := relinkBuiltHook.Load(); hook != nil {
		(*hook)()
	}
	if next == current {
		return current.dir, false, nil
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if index >= len(o.layers) || o.layers[index] != fs.FS(current) {
		return "", false, errRelinkRace
	}
	o.installLayerLocked(index, next)
	return next.dir, true, nil
}

// LayerDir returns the directory that the named directory layer serves, and ""
// for an unknown name or a layer that is not a directory layer. It is the
// directory that a scan of the layer reads, without resolving anything again.
func (o *OverlayFS) LayerDir(name string) string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	for i, layer := range o.layers {
		if o.layerNameLocked(i) != name {
			continue
		}
		if disk, ok := layer.(*diskLayer); ok {
			return disk.dir
		}
		return ""
	}
	return ""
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
		f, err := openInLayer(layers[i], name, nil)
		if err == nil {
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

// layerNameLocked is layerName for a caller that already holds mu.
func (o *OverlayFS) layerNameLocked(i int) string {
	if i < len(o.layerNames) {
		return o.layerNames[i]
	}
	return fmt.Sprintf("layer-%d", i)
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

// openInLayer opens name in one layer. A directory layer decides the caller's
// policy and the type rule inside its walk; any other layer has no links to
// resolve, so only the requested path is available to the policy.
func openInLayer(layer fs.FS, name string, allow func(rel string) bool) (fs.File, error) {
	if dl, ok := layer.(*diskLayer); ok {
		return dl.open(name, allow)
	}
	f, err := layer.Open(name)
	if err != nil {
		return nil, err
	}
	if allow != nil && !allow(name) {
		_ = f.Close()
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return f, nil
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

// Compile-time interface checks.
var (
	_ fs.FS         = (*OverlayFS)(nil)
	_ fs.ReadFileFS = (*OverlayFS)(nil)
	_ fs.ReadDirFS  = (*OverlayFS)(nil)
	_ fs.StatFS     = (*OverlayFS)(nil)
)
