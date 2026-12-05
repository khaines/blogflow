//! Sliding-window rate limiter with LRU eviction (port of the
//! `rateLimiter` in `internal/gitops/webhook.go`). Entries whose timestamps
//! are all older than the rate window are lazily evicted; at capacity the
//! least-recently-seen IP is evicted instead of clearing the map.

use std::collections::HashMap;
use std::sync::Mutex;
use std::time::{Duration, Instant};

/// Maximum tracked client IPs before LRU eviction (Go `defaultMaxClients`).
pub const DEFAULT_MAX_CLIENTS: usize = 10_000;

struct Entry {
    timestamps: Vec<Instant>,
}

/// A sliding-window, per-IP rate limiter.
pub struct RateLimiter {
    limit: usize,
    window: Duration,
    max_size: usize,
    entries: Mutex<HashMap<String, Entry>>,
    // LRU order: most-recently-seen first.
    order: Mutex<Vec<String>>,
    now: Box<dyn Fn() -> Instant + Send + Sync>,
}

impl RateLimiter {
    /// Creates a limiter allowing `limit` requests per minute per IP.
    /// A non-positive limit disables the limiter (returns `None`, the Go
    /// `newRateLimiter(limit <= 0) == nil` contract).
    pub fn new(limit: i64) -> Option<RateLimiter> {
        if limit <= 0 {
            return None;
        }
        Some(RateLimiter {
            limit: limit as usize,
            window: Duration::from_secs(60),
            max_size: DEFAULT_MAX_CLIENTS,
            entries: Mutex::new(HashMap::new()),
            order: Mutex::new(Vec::new()),
            now: Box::new(Instant::now),
        })
    }

    /// Creates a limiter with an injectable clock (for tests).
    pub fn with_clock(
        limit: i64,
        now: Box<dyn Fn() -> Instant + Send + Sync>,
    ) -> Option<RateLimiter> {
        let mut rl = RateLimiter::new(limit)?;
        rl.now = now;
        Some(rl)
    }

    /// Records a request from `ip`; returns false when the per-IP budget is
    /// exhausted.
    pub fn allow(&self, ip: &str) -> bool {
        let mut entries = self.entries.lock().expect("rate limiter poisoned");
        let mut order = self.order.lock().expect("rate limiter LRU poisoned");
        let now = (self.now)();

        // Lazy TTL eviction from the back of the LRU list.
        self.evict_expired(&mut entries, &mut order, now);

        if let Some(entry) = entries.get_mut(ip) {
            // MoveToFront.
            order.retain(|x| x != ip);
            order.insert(0, ip.to_string());

            entry.timestamps.retain(|ts| *ts + self.window > now);
            if entry.timestamps.len() >= self.limit {
                return false;
            }
            entry.timestamps.push(now);
            return true;
        }

        // New IP — evict least-recently-seen if at capacity.
        while entries.len() >= self.max_size {
            self.evict_oldest(&mut entries, &mut order);
        }
        order.insert(0, ip.to_string());
        entries.insert(
            ip.to_string(),
            Entry {
                timestamps: vec![now],
            },
        );
        true
    }

    fn evict_expired(
        &self,
        entries: &mut HashMap<String, Entry>,
        order: &mut Vec<String>,
        now: Instant,
    ) {
        while let Some(back) = order.last().cloned() {
            let expired = match entries.get(&back) {
                None => true,
                Some(e) => e
                    .timestamps
                    .last()
                    .is_none_or(|ts| *ts + self.window <= now),
            };
            if !expired {
                break;
            }
            order.pop();
            entries.remove(&back);
        }
    }

    fn evict_oldest(&self, entries: &mut HashMap<String, Entry>, order: &mut Vec<String>) {
        if let Some(back) = order.pop() {
            entries.remove(&back);
        }
    }
}
