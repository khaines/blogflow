//! TTL-bounded rendered-HTML cache (port of `internal/content/cache.go`).
//!
//! Quoted first-16-bytes sha256 ETag; full invalidation after reloads;
//! eviction that is *not* a strict LRU: the first expired entry is
//! preferred at capacity, else an arbitrary entry.

use std::collections::HashMap;
use std::sync::{Arc, RwLock};
use std::time::SystemTime;
#[cfg(test)]
use std::time::UNIX_EPOCH;

use blogflow_config::CacheConfig;

/// A cached HTML fragment and its metadata.
#[derive(Debug, Clone)]
pub struct CacheEntry {
    /// Rendered HTML bytes.
    pub html: Vec<u8>,
    /// Quoted first-16-bytes sha256 ETag.
    pub etag: String,
    /// Insertion time.
    pub modified: SystemTime,
    /// TTL expiry.
    pub expiry: SystemTime,
}

impl CacheEntry {
    fn expired(&self, now: SystemTime) -> bool {
        now > self.expiry
    }
}

/// Thread-safe, TTL-bounded rendered-HTML cache.
pub struct Cache {
    entries: RwLock<HashMap<String, CacheEntry>>,
    max_entries: i64,
    ttl: std::time::Duration,
    now: Arc<dyn Fn() -> SystemTime + Send + Sync>,
}

impl Cache {
    /// Creates a cache governed by `cfg` (defensive defaults for
    /// zero/negative max entries or TTL).
    pub fn new(cfg: &CacheConfig) -> Cache {
        Cache::with_clock(cfg, Arc::new(SystemTime::now))
    }

    /// Creates a cache with an injectable clock (for TTL tests).
    pub fn with_clock(cfg: &CacheConfig, now: Arc<dyn Fn() -> SystemTime + Send + Sync>) -> Cache {
        let max_entries = if cfg.max_entries <= 0 {
            1000
        } else {
            cfg.max_entries
        };
        let ttl = if cfg.ttl.is_zero() {
            std::time::Duration::from_secs(3600)
        } else {
            cfg.ttl
        };
        Cache {
            entries: RwLock::new(HashMap::new()),
            max_entries,
            ttl,
            now,
        }
    }

    /// Returns the cached HTML for `key` when present and unexpired.
    pub fn get(&self, key: &str) -> Option<Vec<u8>> {
        let entries = self.entries.read().expect("cache poisoned");
        let entry = entries.get(key)?;
        if entry.expired((self.now)()) {
            return None;
        }
        Some(entry.html.clone())
    }

    /// Returns a snapshot of the entry for `key` when unexpired.
    pub fn get_entry(&self, key: &str) -> Option<CacheEntry> {
        let entries = self.entries.read().expect("cache poisoned");
        let entry = entries.get(key)?;
        if entry.expired((self.now)()) {
            return None;
        }
        Some(entry.clone())
    }

    /// Stores rendered HTML under `key` with the configured TTL. At
    /// capacity an expired entry is preferred for eviction; otherwise an
    /// arbitrary entry is removed (not a strict LRU).
    pub fn set(&self, key: &str, html: &[u8]) {
        let now = (self.now)();
        use sha2::{Digest, Sha256};
        let mut hasher = Sha256::new();
        hasher.update(html);
        let digest = hasher.finalize();
        let etag = format!("\"{}\"", hex::encode(&digest[..16]));

        let entry = CacheEntry {
            html: html.to_vec(),
            etag,
            modified: now,
            expiry: now + self.ttl,
        };

        let mut entries = self.entries.write().expect("cache poisoned");
        if entries.contains_key(key) {
            entries.insert(key.to_string(), entry);
            return;
        }
        if (entries.len() as i64) >= self.max_entries {
            // Prefer an expired entry; else an arbitrary one.
            let victim = entries
                .iter()
                .find(|(_, e)| e.expired(now))
                .map(|(k, _)| k.clone())
                .or_else(|| entries.keys().next().cloned());
            if let Some(v) = victim {
                entries.remove(&v);
            }
        }
        entries.insert(key.to_string(), entry);
    }

    /// Removes a single entry by key.
    pub fn invalidate(&self, key: &str) {
        self.entries.write().expect("cache poisoned").remove(key);
    }

    /// Removes every entry from the cache.
    pub fn invalidate_all(&self) {
        self.entries.write().expect("cache poisoned").clear();
    }

    /// Number of entries currently stored (including expired).
    pub fn len(&self) -> usize {
        self.entries.read().expect("cache poisoned").len()
    }

    /// True when the cache holds no entries.
    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }
}

/// Convenience: current time as a [`SystemTime`].
pub fn now() -> SystemTime {
    SystemTime::now()
}

/// Builds a [`SystemTime`] from a whole-second offset (test helper).
#[cfg(test)]
pub fn at(second: u64) -> SystemTime {
    UNIX_EPOCH + std::time::Duration::from_secs(second)
}
