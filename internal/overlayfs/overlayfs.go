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
	"path"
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

// layerView is one layer of a consistent snapshot: the layer filesystem and,
// for a directory-backed layer, the os.Root that confines it.
//
// root is non-nil only for disk layers opened through os.Root (NewFromPaths,
// ReplaceDiskLayer). Layers backed by any other fs.FS implementation
// (embed.FS, fstest.MapFS, a bare os.DirFS) keep a nil root and are trusted
// as given; the overlay cannot confine them further.
type layerView struct {
	fsys fs.FS
	root *os.Root
}

// OverlayFS is a layered filesystem where higher-priority layers
// shadow lower ones. It implements fs.FS, fs.StatFS, fs.ReadFileFS,
// and fs.ReadDirFS.
type OverlayFS struct {
	layers     []fs.FS
	layerNames []string
	// layerRoots runs parallel to layers and holds the *os.Root that backs a
	// disk layer, or nil. Guarded by mu.
	layerRoots []*os.Root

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
		layerRoots:         make([]*os.Root, len(filtered)),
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
//
// Each directory layer is opened with os.OpenRoot and the overlay serves it
// through (*os.Root).FS(), so every path is resolved beneath the layer root
// by the kernel (RESOLVE_BENEATH on Linux, the equivalent elsewhere). A symlink
// inside the layer can therefore never reach outside it — not on Open, and not
// on ReadDir, which previously had no symlink check at all.
func NewFromPaths(themePath, contentPath, configPath string, defaults fs.FS) (*OverlayFS, error) {
	if !goVersionAtLeast(1, 27) {
		panic(fmt.Sprintf("blogflow: Go 1.27+ required for os.Root-backed layers, got %s", runtime.Version()))
	}

	var layers []fs.FS
	var names []string
	var roots []*os.Root

	// closeRoots releases the directory handles taken so far when a later
	// layer fails to open.
	closeRoots := func() {
		for _, r := range roots {
			_ = r.Close()
		}
	}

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
			closeRoots()
			return nil, fmt.Errorf("overlayfs: resolve %s path %q: %w", p.name, p.path, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			closeRoots()
			return nil, fmt.Errorf("overlayfs: stat %s path %q: %w", p.name, resolved, err)
		}
		if !info.IsDir() {
			closeRoots()
			return nil, fmt.Errorf("overlayfs: %s path %q is not a directory", p.name, resolved)
		}
		root, err := os.OpenRoot(resolved)
		if err != nil {
			closeRoots()
			return nil, fmt.Errorf("overlayfs: open %s root %q: %w", p.name, resolved, err)
		}
		roots = append(roots, root)
		layers = append(layers, root.FS())
		names = append(names, p.name)
	}

	if defaults != nil {
		layers = append(layers, defaults)
		names = append(names, "defaults")
	}

	ofs := NewOverlayFS(layers...).WithLayerNames(names)
	for i, root := range roots {
		if i < len(ofs.layerRoots) {
			ofs.layerRoots[i] = root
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
func (o *OverlayFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		if o.metrics != nil {
			o.metrics.pathRejected.WithLabelValues(classifyInvalidPath(name)).Inc()
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	// Refuse VCS metadata by name before any layer lookup, so every
	// operation answers ErrPermission whatever the layer's case sensitivity.
	if hasGitComponent(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}

	var start time.Time
	if o.metrics != nil {
		start = time.Now()
	}

	view := o.snapshotLayers()
	negCacheGen := o.negCacheGen.Load()
	runNegCacheAfterLayerSnapshotHook()

	startLayer := 0
	negCacheHit := false
	cachedFirstCandidateLayer := -1
	if entry, ok := o.negCacheLookup(name); ok {
		negCacheHit = true
		cachedFirstCandidateLayer = entry.firstCandidateLayer
		if entry.firstCandidateLayer < len(view) {
			startLayer = entry.firstCandidateLayer
			if o.metrics != nil {
				o.metrics.negCacheHit.Inc()
			}
		}
	}

	for i := startLayer; i < len(view); i++ {
		f, err := view[i].fsys.Open(name)
		if err == nil {
			// The os.Root behind a disk layer already confined this open to the
			// layer root, so the only check left is the .git policy.
			if view[i].root != nil {
				if gitErr := checkGitSafe(view[i].root, name); gitErr != nil {
					_ = f.Close()
					return nil, gitErr
				}
			}
			// Cache: record that layers [0, i) don't have this path
			if i > 0 && (!negCacheHit || i != cachedFirstCandidateLayer) {
				o.negCacheStoreWithGeneration(name, negCacheEntry{firstCandidateLayer: i}, negCacheGen)
			}
			if o.metrics != nil {
				o.metrics.resolveDuration.WithLabelValues("open").Observe(time.Since(start).Seconds())
				o.metrics.layerHitTotal.WithLabelValues(o.layerName(i)).Inc()
			}
			// The VCS-metadata rule is a policy of the overlay, not of os.Root,
			// so it applies to directory handles from every kind of layer.
			return hideGitInDir(f), nil
		}
		if !isNotExist(err) {
			return nil, err // EACCES, EIO, root escape — propagate immediately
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
	// Refuse VCS metadata by name before any layer lookup, so every
	// operation answers ErrPermission whatever the layer's case sensitivity.
	if hasGitComponent(name) {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrPermission}
	}

	var start time.Time
	if o.metrics != nil {
		start = time.Now()
	}

	view := o.snapshotLayers()
	negCacheGen := o.negCacheGen.Load()
	runNegCacheAfterLayerSnapshotHook()

	startLayer := 0
	negCacheHit := false
	cachedFirstCandidateLayer := -1
	if entry, ok := o.negCacheLookup(name); ok {
		negCacheHit = true
		cachedFirstCandidateLayer = entry.firstCandidateLayer
		if entry.firstCandidateLayer < len(view) {
			startLayer = entry.firstCandidateLayer
			if o.metrics != nil {
				o.metrics.negCacheHit.Inc()
			}
		}
	}

	for i := startLayer; i < len(view); i++ {
		f, err := view[i].fsys.Open(name)
		if err == nil {
			// The os.Root behind a disk layer already confined this open to the
			// layer root, so the only check left is the .git policy.
			if view[i].root != nil {
				if gitErr := checkGitSafe(view[i].root, name); gitErr != nil {
					_ = f.Close()
					return nil, gitErr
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
	// Refuse VCS metadata by name before any layer lookup, so every
	// operation answers ErrPermission whatever the layer's case sensitivity.
	if hasGitComponent(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrPermission}
	}

	var start time.Time
	if o.metrics != nil {
		start = time.Now()
	}

	view := o.snapshotLayers()

	merged := make(map[string]fs.DirEntry)
	found := false

	for i := len(view) - 1; i >= 0; i-- {
		// The os.Root behind a disk layer refuses to list a directory that
		// resolves outside the layer root; the .git policy still applies.
		if view[i].root != nil {
			if err := checkGitSafe(view[i].root, name); err != nil {
				return nil, err
			}
		}
		entries, err := fs.ReadDir(view[i].fsys, name)
		if err != nil {
			if isNotExist(err) {
				continue
			}
			return nil, err // EACCES, EIO, root escape — propagate
		}
		found = true
		for _, e := range entries {
			if strings.EqualFold(e.Name(), ".git") {
				continue // never advertise VCS metadata in listings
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
	// Refuse VCS metadata by name before any layer lookup, so every
	// operation answers ErrPermission whatever the layer's case sensitivity.
	if hasGitComponent(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrPermission}
	}

	var start time.Time
	if o.metrics != nil {
		start = time.Now()
	}

	view := o.snapshotLayers()
	negCacheGen := o.negCacheGen.Load()
	runNegCacheAfterLayerSnapshotHook()

	startLayer := 0
	negCacheHit := false
	cachedFirstCandidateLayer := -1
	if entry, ok := o.negCacheLookup(name); ok {
		negCacheHit = true
		cachedFirstCandidateLayer = entry.firstCandidateLayer
		if entry.firstCandidateLayer < len(view) {
			startLayer = entry.firstCandidateLayer
			if o.metrics != nil {
				o.metrics.negCacheHit.Inc()
			}
		}
	}

	for i := startLayer; i < len(view); i++ {
		if view[i].root != nil {
			if gitErr := checkGitSafe(view[i].root, name); gitErr != nil {
				return nil, gitErr
			}
		}
		if sfs, ok := view[i].fsys.(fs.StatFS); ok {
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
			f, err := view[i].fsys.Open(name)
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

// ReplaceLayer atomically replaces a layer's backing fs.FS and clears
// its negative cache entries. Used after git-sync symlink swaps where
// the base directory path has changed.
//
// A replacement that is not backed by an os.Root loses the kernel-enforced
// layer confinement and the .git policy check for that layer; prefer
// ReplaceDiskLayer when the new backing is a directory. Any os.Root held by
// the replaced layer is released, so a caller that keeps using the old fs.FS
// sees its opens fail closed rather than serve a stale root.
func (o *OverlayFS) ReplaceLayer(layerIndex int, newFS fs.FS) error {
	o.mu.Lock()
	if layerIndex < 0 || layerIndex >= len(o.layers) {
		o.mu.Unlock()
		return fmt.Errorf("overlayfs: layer index %d out of range [0, %d)", layerIndex, len(o.layers))
	}
	o.layers[layerIndex] = newFS
	oldRoot := o.layerRoots[layerIndex]
	o.layerRoots[layerIndex] = nil
	done := o.invalidateFromLayerLocked(layerIndex)
	o.mu.Unlock()

	done()
	if oldRoot != nil {
		_ = oldRoot.Close()
	}
	return nil
}

// ReplaceDiskLayer atomically replaces a layer with a directory opened through
// os.OpenRoot, so the new backing keeps the kernel-enforced confinement and the
// .git policy check. It is the race-safe counterpart to ReplaceLayer for
// git-sync symlink swaps and go-git checkouts.
func (o *OverlayFS) ReplaceDiskLayer(layerIndex int, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("overlayfs: open root for layer %d dir %q: %w", layerIndex, dir, err)
	}

	o.mu.Lock()
	if layerIndex < 0 || layerIndex >= len(o.layers) {
		o.mu.Unlock()
		_ = root.Close()
		return fmt.Errorf("overlayfs: layer index %d out of range [0, %d)", layerIndex, len(o.layers))
	}
	o.layers[layerIndex] = root.FS()
	oldRoot := o.layerRoots[layerIndex]
	o.layerRoots[layerIndex] = root
	done := o.invalidateFromLayerLocked(layerIndex)
	o.mu.Unlock()

	done()
	if oldRoot != nil {
		_ = oldRoot.Close()
	}
	return nil
}

// invalidateFromLayerLocked drops negative cache entries that reference
// layerIndex or any lower layer. o.mu must be held; the returned function
// releases the cache shard locks and must be called after o.mu is released so
// the lock order (o.mu before shard locks) stays consistent with lookups.
func (o *OverlayFS) invalidateFromLayerLocked(layerIndex int) func() {
	o.lockAllNegCacheShards()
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
	return o.unlockAllNegCacheShards
}

// Close releases the directory handles held by disk-backed layers. The overlay
// must not be used again afterwards; further disk-layer operations fail closed.
// Close is idempotent.
func (o *OverlayFS) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()

	var errs []error
	for i, root := range o.layerRoots {
		if root == nil {
			continue
		}
		o.layerRoots[i] = nil
		if err := root.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// snapshotLayers returns a consistent view of the layers and the disk roots
// that confine them. Safe to call concurrently with ReplaceLayer and Close.
func (o *OverlayFS) snapshotLayers() []layerView {
	o.mu.RLock()
	defer o.mu.RUnlock()

	view := make([]layerView, len(o.layers))
	for i, l := range o.layers {
		view[i] = layerView{fsys: l}
		if i < len(o.layerRoots) {
			view[i].root = o.layerRoots[i]
		}
	}
	return view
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
	if hasGitComponent(name) {
		return nil, &fs.PathError{Op: "resolve", Path: name, Err: fs.ErrPermission}
	}

	o.mu.RLock()
	view := make([]layerView, len(o.layers))
	for i, l := range o.layers {
		view[i] = layerView{fsys: l}
		if i < len(o.layerRoots) {
			view[i].root = o.layerRoots[i]
		}
	}
	names := make([]string, len(o.layerNames))
	copy(names, o.layerNames)
	o.mu.RUnlock()

	for i := 0; i < len(view); i++ {
		f, err := view[i].fsys.Open(name)
		if err == nil {
			// The os.Root behind a disk layer already confined this open to the
			// layer root, so the only check left is the .git policy.
			if view[i].root != nil {
				if gitErr := checkGitSafe(view[i].root, name); gitErr != nil {
					_ = f.Close()
					return nil, gitErr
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

// maxSymlinkFollows bounds symlink chasing inside a layer, mirroring the
// kernel's own limit so a symlink loop fails closed instead of spinning.
const maxSymlinkFollows = 40

// errLayerPathDenied is the denial for a layer path that resolves somewhere the
// overlay refuses to serve. It is surfaced as fs.ErrPermission (HTTP 403) and,
// not being fs.ErrNotExist, never falls through to a lower layer.
func errLayerPathDenied(name string) error {
	return &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
}

// resolveWithinRoot returns the layer-relative path name resolves to inside
// root, following symlinks. Every lookup goes through root, so an intermediate
// result can never point outside the layer root: os.Root refuses absolute
// targets and ".." escapes. That is what closes the symlink TOCTOU window —
// containment is decided at open time by the kernel, not by a check that runs
// after the fact.
func resolveWithinRoot(root *os.Root, name string) (string, error) {
	pending := strings.Split(name, "/")
	resolved := ""
	follows := 0

	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]

		switch comp {
		case "", ".":
			continue
		case "..":
			// Only reachable through a symlink target; fs.ValidPath rejects it
			// in the request path. Walking above the root is an escape.
			if resolved == "" {
				return "", errLayerPathDenied(name)
			}
			if i := strings.LastIndexByte(resolved, '/'); i >= 0 {
				resolved = resolved[:i]
			} else {
				resolved = ""
			}
			continue
		}

		next := comp
		if resolved != "" {
			next = resolved + "/" + comp
		}
		info, err := root.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			resolved = next
			continue
		}

		follows++
		if follows > maxSymlinkFollows {
			return "", errLayerPathDenied(name)
		}
		target, err := root.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) || path.IsAbs(target) {
			return "", errLayerPathDenied(name)
		}
		pending = append(strings.Split(target, "/"), pending...)
	}

	if resolved == "" {
		return ".", nil
	}
	return resolved, nil
}

// checkGitSafe enforces the .git rule: a path that resolves, inside the layer
// root, into a .git directory is refused. Content layers are git clones, and
// .git/config can hold the remote URL, so a symlink committed to the content
// repo (e.g. static/x -> ../.git/config) must not be able to publish it.
//
// Escaping the layer root is no longer this function's job: disk layers are
// served through os.Root, which cannot leave the root at all, and the .git
// directory it can still reach is inside it.
func checkGitSafe(root *os.Root, name string) error {
	resolved, err := resolveWithinRoot(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Nothing at this path in this layer: let the layer report the miss
			// so the overlay falls through as usual.
			return nil
		}
		// The path resolved somewhere we refuse to follow (or changed under us
		// between the open and the check). Fail closed.
		return errLayerPathDenied(name)
	}
	if hasGitComponent(resolved) {
		return errLayerPathDenied(name)
	}
	return nil
}

// hideGitInDir wraps an opened directory so its ReadDir omits .git, as
// OverlayFS.ReadDir does. Callers such as http.FileServerFS list a directory
// through the handle Open returns, not through ReadDir. Regular files are
// returned unchanged so they keep io.Seeker and friends.
func hideGitInDir(f fs.File) fs.File {
	d, ok := f.(fs.ReadDirFile)
	if !ok {
		return f
	}
	if info, err := f.Stat(); err != nil || !info.IsDir() {
		return f
	}
	return gitHidingDir{d}
}

type gitHidingDir struct{ fs.ReadDirFile }

func (d gitHidingDir) ReadDir(n int) ([]fs.DirEntry, error) {
	for {
		entries, err := d.ReadDirFile.ReadDir(n)
		kept := entries[:0]
		for _, e := range entries {
			if !strings.EqualFold(e.Name(), ".git") {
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

// hasGitComponent reports whether any element of the slash-separated path is
// ".git" (case-insensitive, for case-insensitive filesystems).
func hasGitComponent(name string) bool {
	for _, elem := range strings.Split(name, "/") {
		if strings.EqualFold(elem, ".git") {
			return true
		}
	}
	return false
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
