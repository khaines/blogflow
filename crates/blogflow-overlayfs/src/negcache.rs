//! Negative cache: a 16-shard approximate LRU with generation-based
//! invalidation (port of the `negCache*` machinery in overlayfs.go).
//!
//! Each shard is an independent `Mutex` guarding a `HashMap` plus an LRU
//! order (`VecDeque`, front = most recently used). Stores and lookups
//! capture the cache generation; a store captured under an older generation
//! is dropped so stale misses cannot be resurrected after a layer changes.

use std::collections::{HashMap, VecDeque};
use std::sync::atomic::{AtomicI64, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard};

/// Spreads exact-LRU bookkeeping across independent locks. Sixteen shards
/// keeps hot-path contention low without making invalidation — which is
/// infrequent and locks all shards — unnecessarily expensive.
pub(crate) const NEG_CACHE_SHARD_COUNT: usize = 16;

const DEFAULT_MAX_ENTRIES: i64 = 100_000;

/// Tracks paths confirmed absent from upper layers.
#[derive(Debug, Clone, Copy)]
pub(crate) struct NegCacheEntry {
    /// Index of the first layer that may contain this path. Layers
    /// `[0, first_candidate_layer)` are known misses and skipped on
    /// subsequent lookups.
    pub first_candidate_layer: usize,
}

struct Shard {
    map: HashMap<String, NegCacheEntry>,
    /// LRU order; front = most recently used, back = eviction candidate.
    order: VecDeque<String>,
}

impl Shard {
    fn new() -> Self {
        Self {
            map: HashMap::new(),
            order: VecDeque::new(),
        }
    }

    fn move_to_front(&mut self, key: &str) {
        if let Some(pos) = self.order.iter().position(|k| k == key) {
            self.order.remove(pos);
            self.order.push_front(key.to_string());
        }
    }
}

/// The sharded negative cache.
pub(crate) struct NegCache {
    shards: Vec<Mutex<Shard>>,
    /// Bumped on every invalidation. Stores captured under an older
    /// generation are dropped so stale misses cannot be resurrected.
    gen: AtomicU64,
    size: AtomicI64,
    max_entries: AtomicI64,
}

impl Default for NegCache {
    fn default() -> Self {
        Self::new()
    }
}

impl NegCache {
    pub(crate) fn new() -> Self {
        Self {
            shards: (0..NEG_CACHE_SHARD_COUNT)
                .map(|_| Mutex::new(Shard::new()))
                .collect(),
            gen: AtomicU64::new(0),
            size: AtomicI64::new(0),
            max_entries: AtomicI64::new(DEFAULT_MAX_ENTRIES),
        }
    }

    /// FNV-1a shard index (Go `negCacheShardIndex`).
    pub(crate) fn shard_index(name: &str) -> usize {
        let mut h: u32 = 2166136261;
        for b in name.as_bytes() {
            h ^= u32::from(*b);
            h = h.wrapping_mul(16777619);
        }
        (h % NEG_CACHE_SHARD_COUNT as u32) as usize
    }

    fn shard(&self, name: &str) -> &Mutex<Shard> {
        &self.shards[Self::shard_index(name)]
    }

    pub(crate) fn generation(&self) -> u64 {
        self.gen.load(Ordering::Acquire)
    }

    /// Per-shard capacity: `ceil(max / shardCount)`, minimum 1.
    fn shard_capacity(&self) -> i64 {
        let max = self.max_entries.load(Ordering::Relaxed);
        let capacity = max.div_euclid(NEG_CACHE_SHARD_COUNT as i64);
        let capacity = if max % NEG_CACHE_SHARD_COUNT as i64 != 0 {
            capacity + 1
        } else {
            capacity
        };
        capacity.max(1)
    }

    /// Looks up a path, refreshing its recency. Returns the cached entry.
    pub(crate) fn lookup(&self, name: &str) -> Option<NegCacheEntry> {
        let mut shard = self.shard(name).lock().expect("negcache poisoned");
        let entry = shard.map.get(name).copied()?;
        shard.move_to_front(name);
        Some(entry)
    }

    /// Stores an entry under the current generation.
    #[allow(dead_code)]
    pub(crate) fn store(&self, name: &str, entry: NegCacheEntry) {
        self.store_with_generation(name, entry, self.generation());
    }

    /// Stores an entry captured under `gen`; drops the store when the cache
    /// generation has moved on.
    pub(crate) fn store_with_generation(&self, name: &str, entry: NegCacheEntry, gen: u64) {
        if self.max_entries.load(Ordering::Relaxed) <= 0 {
            return;
        }
        // Fast fail before taking the shard lock: drops stores from resolves
        // that began before an invalidation changed the cache generation.
        if self.generation() != gen {
            return;
        }

        let mut shard = self.shard(name).lock().expect("negcache poisoned");

        // Re-check under the shard lock so an invalidation that waited on
        // this shard cannot be followed by a stale store from the old
        // generation.
        if self.generation() != gen {
            return;
        }

        if let Some(existing) = shard.map.get_mut(name) {
            *existing = entry;
            shard.move_to_front(name);
            return;
        }

        if shard.order.len() as i64 >= self.shard_capacity() {
            if let Some(oldest) = shard.order.pop_back() {
                shard.map.remove(&oldest);
                self.size.fetch_sub(1, Ordering::Release);
            }
        }

        shard.map.insert(name.to_string(), entry);
        shard.order.push_front(name.to_string());
        self.size.fetch_add(1, Ordering::Release);
    }

    /// Total entries across all shards.
    pub(crate) fn len(&self) -> i64 {
        let mut total = 0i64;
        for shard in &self.shards {
            let shard = shard.lock().expect("negcache poisoned");
            total += shard.map.len() as i64;
        }
        total
    }

    /// Locks every shard in order (Go `lockAllNegCacheShards`).
    fn lock_all(&self) -> Vec<MutexGuard<'_, Shard>> {
        let mut guards = Vec::with_capacity(self.shards.len());
        for shard in &self.shards {
            guards.push(shard.lock().expect("negcache poisoned"));
        }
        guards
    }

    /// Clears entries whose first-candidate layer is `>= layer_index`,
    /// bumping the generation. `hook` runs while all shard locks are held
    /// (test synchronization point; nil in production).
    pub(crate) fn invalidate_layer(
        &self,
        layer_index: usize,
        hook: Option<&Arc<dyn Fn() + Send + Sync>>,
    ) {
        let mut guards = self.lock_all();
        if let Some(hook) = hook {
            hook();
        }
        for guard in &mut guards {
            let shard = &mut **guard;
            let stale: Vec<String> = shard
                .map
                .iter()
                .filter(|(_, e)| e.first_candidate_layer >= layer_index)
                .map(|(k, _)| k.clone())
                .collect();
            for key in stale {
                shard.map.remove(&key);
                shard.order.retain(|k| k != &key);
                self.size.fetch_sub(1, Ordering::Release);
            }
        }
        self.gen.fetch_add(1, Ordering::Release);
        drop(guards);
    }

    /// Clears the entire negative cache (Go `InvalidateAll`).
    pub(crate) fn invalidate_all(&self, hook: Option<&Arc<dyn Fn() + Send + Sync>>) {
        let mut guards = self.lock_all();
        if let Some(hook) = hook {
            hook();
        }
        for guard in &mut guards {
            let shard = &mut **guard;
            shard.map.clear();
            shard.order.clear();
        }
        self.size.store(0, Ordering::Release);
        self.gen.fetch_add(1, Ordering::Release);
        drop(guards);
    }

    /// Test-only: total entry bound setter (Go tests write
    /// `ofs.maxNegCacheEntries` directly).
    #[cfg(test)]
    #[allow(dead_code)]
    pub(crate) fn set_max_entries(&self, max: i64) {
        self.max_entries.store(max, Ordering::Relaxed);
    }

    /// Test-only: whether the shard for `name` contains `name`.
    #[cfg(test)]
    #[allow(dead_code)]
    pub(crate) fn contains(&self, name: &str) -> bool {
        self.shard(name)
            .lock()
            .expect("negcache poisoned")
            .map
            .contains_key(name)
    }

    /// Test-only: every shard's map length equals its LRU length (Go
    /// `assertNegCacheListSync`).
    #[cfg(test)]
    #[allow(dead_code)]
    pub(crate) fn lists_in_sync(&self) -> bool {
        self.shards.iter().all(|shard| {
            let shard = shard.lock().expect("negcache poisoned");
            shard.map.len() == shard.order.len()
                && shard.order.iter().all(|k| shard.map.contains_key(k))
        })
    }
}
